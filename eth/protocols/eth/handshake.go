// Copyright 2020 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package eth

import (
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/forkid"
	"github.com/ethereum/go-ethereum/metrics"
	"github.com/ethereum/go-ethereum/p2p"
)

const (
	// handshakeTimeout is the maximum allowed time for the `eth` handshake to
	// complete before dropping the connection.= as malicious.
	handshakeTimeout = 5 * time.Second
)

// chainReader is what Handshake needs from the chain. It extends the
// forkid interface with GetTd, which we restored for clique/eth-66 chains.
type chainReader interface {
	forkid.Blockchain
	GetTd(hash common.Hash, number uint64) *big.Int
}

// Handshake executes the eth protocol handshake, negotiating version number,
// network IDs, difficulties, head and genesis blocks.
func (p *Peer) Handshake(networkID uint64, chain chainReader, rangeMsg BlockRangeUpdatePacket) error {
	var (
		genesis    = chain.Genesis()
		latest     = chain.CurrentHeader()
		forkID     = forkid.NewID(chain.Config(), genesis, latest.Number.Uint64(), latest.Time)
		forkFilter = forkid.NewFilter(chain)
	)

	if p.version <= ETH66 {
		return p.handshake66(networkID, genesis.Hash(), forkID, forkFilter, rangeMsg, chain)
	}

	// TD is the fork-choice authority on clique/PoSA chains; advertise it for
	// the announced head so peers can rank us by chain weight (see bestPeer).
	td := chain.GetTd(rangeMsg.LatestBlockHash, rangeMsg.LatestBlock)

	errc := make(chan error, 2)
	go func() {
		pkt := &StatusPacket{
			ProtocolVersion: uint32(p.version),
			NetworkID:       networkID,
			Genesis:         genesis.Hash(),
			ForkID:          forkID,
			EarliestBlock:   rangeMsg.EarliestBlock,
			LatestBlock:     rangeMsg.LatestBlock,
			LatestBlockHash: rangeMsg.LatestBlockHash,
			TD:              td,
		}
		errc <- p2p.Send(p.rw, StatusMsg, pkt)
	}()
	var status StatusPacket // safe to read after two values have been received from errc
	go func() {
		errc <- p.readStatus(networkID, &status, genesis.Hash(), forkFilter)
	}()

	return waitForHandshake(errc, p)
}

// handshake66 performs the legacy eth/66 status exchange (TD + Head fields)
// for back-compat with pre-merge geth nodes. The peer's lastRange is
// synthesized from the announced head hash so downstream code that consults
// peer.BlockRange() keeps working; the LatestBlock number will be filled in
// once we receive a NewBlock or fetch one header for the announced head hash.
func (p *Peer) handshake66(networkID uint64, genesis common.Hash, forkID forkid.ID, forkFilter forkid.Filter, rangeMsg BlockRangeUpdatePacket, chain chainReader) error {
	// TD is required by eth/66 for fork choice. We restored on-chain TD
	// tracking for clique chains (see core/rawdb.WriteTd) so chain.GetTd
	// returns the real cumulative difficulty. Old pre-merge geth's
	// chainSyncer compares peer.TD > local.TD to decide whether to start
	// a sync, so the value must be the actual TD — no fallback.
	td := chain.GetTd(rangeMsg.LatestBlockHash, rangeMsg.LatestBlock)

	errc := make(chan error, 2)
	go func() {
		pkt := &StatusPacket66{
			ProtocolVersion: uint32(p.version),
			NetworkID:       networkID,
			TD:              td,
			Head:            rangeMsg.LatestBlockHash,
			Genesis:         genesis,
			ForkID:          forkID,
		}
		errc <- p2p.Send(p.rw, StatusMsg, pkt)
	}()
	var status StatusPacket66
	go func() {
		errc <- p.readStatus66(networkID, &status, genesis, forkFilter, rangeMsg)
	}()
	return waitForHandshake(errc, p)
}

func (p *Peer) readStatus(networkID uint64, status *StatusPacket, genesis common.Hash, forkFilter forkid.Filter) error {
	if err := p.readStatusMsg(status); err != nil {
		return err
	}
	if status.NetworkID != networkID {
		return fmt.Errorf("%w: %d (!= %d)", errNetworkIDMismatch, status.NetworkID, networkID)
	}
	if uint(status.ProtocolVersion) != p.version {
		return fmt.Errorf("%w: %d (!= %d)", errProtocolVersionMismatch, status.ProtocolVersion, p.version)
	}
	if status.Genesis != genesis {
		return fmt.Errorf("%w: %x (!= %x)", errGenesisMismatch, status.Genesis, genesis)
	}
	if err := forkFilter(status.ForkID); err != nil {
		return fmt.Errorf("%w: %v", errForkIDRejected, err)
	}
	// Handle initial block range. TD rides along as the fork-choice weight.
	initRange := &BlockRangeUpdatePacket{
		EarliestBlock:   status.EarliestBlock,
		LatestBlock:     status.LatestBlock,
		LatestBlockHash: status.LatestBlockHash,
		TD:              status.TD,
	}
	if err := initRange.Validate(); err != nil {
		return fmt.Errorf("%w: %v", errInvalidBlockRange, err)
	}
	p.lastRange.Store(initRange)
	// Mirror head + TD into the fork-choice fields so Head()/peerWithHighestTD
	// see eth/69+ peers uniformly with eth/66 peers.
	p.SetHeadTD(status.LatestBlockHash, status.TD)
	return nil
}

// readStatus66 decodes the legacy eth/66 status packet and synthesizes a
// BlockRangeUpdatePacket from the announced head hash. LatestBlock is left
// as 0 because eth/66 status carries only the head hash, not its number;
// the catch-up path resolves the number via a header request when needed.
func (p *Peer) readStatus66(networkID uint64, status *StatusPacket66, genesis common.Hash, forkFilter forkid.Filter, ourRange BlockRangeUpdatePacket) error {
	if err := p.readStatusMsg(status); err != nil {
		return err
	}
	if status.NetworkID != networkID {
		return fmt.Errorf("%w: %d (!= %d)", errNetworkIDMismatch, status.NetworkID, networkID)
	}
	if uint(status.ProtocolVersion) != p.version {
		return fmt.Errorf("%w: %d (!= %d)", errProtocolVersionMismatch, status.ProtocolVersion, p.version)
	}
	if status.Genesis != genesis {
		return fmt.Errorf("%w: %x (!= %x)", errGenesisMismatch, status.Genesis, genesis)
	}
	if err := forkFilter(status.ForkID); err != nil {
		return fmt.Errorf("%w: %v", errForkIDRejected, err)
	}
	if status.TD != nil && status.TD.BitLen() > 100 {
		return fmt.Errorf("too large total difficulty: bitlen %d", status.TD.BitLen())
	}
	p.head, p.td = status.Head, status.TD
	// Synthesize a BlockRangeUpdatePacket so code that reads BlockRange()
	// (admin RPC, bestPeer) treats this peer uniformly. eth/66 status carries
	// only TD + head hash, not the head's number, so LatestBlock is left 0
	// (unknown) — never fake a block number from TD. TD is the fork-choice
	// authority used by bestPeer; the real head number is resolved on demand
	// via a header fetch.
	if status.TD != nil {
		p.lastRange.Store(&BlockRangeUpdatePacket{
			EarliestBlock:   0,
			LatestBlock:     0,
			LatestBlockHash: status.Head,
			TD:              status.TD,
		})
	}
	return nil
}

// readStatusMsg reads the first message on the connection.
func (p *Peer) readStatusMsg(dst any) error {
	msg, err := p.rw.ReadMsg()
	if err != nil {
		return err
	}
	if msg.Code != StatusMsg {
		return fmt.Errorf("%w: first msg has code %x (!= %x)", errNoStatusMsg, msg.Code, StatusMsg)
	}
	if msg.Size > maxMessageSize {
		return fmt.Errorf("%w: %v > %v", errMsgTooLarge, msg.Size, maxMessageSize)
	}
	if err := msg.Decode(dst); err != nil {
		return err
	}
	return nil
}

func waitForHandshake(errc <-chan error, p *Peer) error {
	timeout := time.NewTimer(handshakeTimeout)
	defer timeout.Stop()
	for range 2 {
		select {
		case err := <-errc:
			if err != nil {
				markError(p, err)
				return err
			}
		case <-timeout.C:
			markError(p, p2p.DiscReadTimeout)
			return p2p.DiscReadTimeout
		}
	}
	return nil
}

// markError registers the error with the corresponding metric.
func markError(p *Peer, err error) {
	if !metrics.Enabled() {
		return
	}
	m := meters.get(p.Inbound())
	switch {
	case errors.Is(err, errNetworkIDMismatch):
		m.networkIDMismatch.Mark(1)
	case errors.Is(err, errProtocolVersionMismatch):
		m.protocolVersionMismatch.Mark(1)
	case errors.Is(err, errGenesisMismatch):
		m.genesisMismatch.Mark(1)
	case errors.Is(err, errForkIDRejected):
		m.forkidRejected.Mark(1)
	case errors.Is(err, p2p.DiscReadTimeout):
		m.timeoutError.Mark(1)
	default:
		m.peerError.Mark(1)
	}
}

// Validate checks basic validity of a block range announcement.
func (p *BlockRangeUpdatePacket) Validate() error {
	if p.EarliestBlock > p.LatestBlock {
		return errors.New("earliest > latest")
	}
	if p.LatestBlockHash == (common.Hash{}) {
		return errors.New("zero latest hash")
	}
	if p.TD != nil && p.TD.BitLen() > 100 {
		return fmt.Errorf("too large total difficulty: bitlen %d", p.TD.BitLen())
	}
	return nil
}
