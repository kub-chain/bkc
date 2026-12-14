// Copyright 2017 The go-ethereum Authors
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

// Package consensus implements different Ethereum consensus engines.
package consensus

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/params"
)

var (
	// SystemAddress is the BKC sentinel address where all transaction fees are
	// accumulated when Chaophraya is active. At the end of each block Clique
	// distributes this balance to the StakeManager contract.
	SystemAddress = common.HexToAddress("0xffffFFFfFFffffffffffffffFfFFFfffFFFfFFfE")
)

// ChainHeaderReader defines a small collection of methods needed to access the local
// blockchain during header verification.
type ChainHeaderReader interface {
	// Config retrieves the blockchain's chain configuration.
	Config() *params.ChainConfig

	// CurrentHeader retrieves the current header from the local chain.
	CurrentHeader() *types.Header

	// GetHeader retrieves a block header from the database by hash and number.
	GetHeader(hash common.Hash, number uint64) *types.Header

	// GetHeaderByNumber retrieves a block header from the database by number.
	GetHeaderByNumber(number uint64) *types.Header

	// GetHeaderByHash retrieves a block header from the database by its hash.
	GetHeaderByHash(hash common.Hash) *types.Header

	// GetTd retrieves the total difficulty from the database by hash and number.
	GetTd(hash common.Hash, number uint64) *big.Int
}

// ChainReader defines a small collection of methods needed to access the local
// blockchain during header and/or uncle verification.
type ChainReader interface {
	ChainHeaderReader

	// GetBlock retrieves a block from the database by hash and number.
	GetBlock(hash common.Hash, number uint64) *types.Block
}

// Engine is an algorithm agnostic consensus engine.
type Engine interface {
	// Author retrieves the Ethereum address of the account that minted the given
	// block, which may be different from the header's coinbase if a consensus
	// engine is based on signatures.
	Author(header *types.Header) (common.Address, error)

	// VerifyHeader checks whether a header conforms to the consensus rules of a
	// given engine.
	VerifyHeader(chain ChainHeaderReader, header *types.Header) error

	// VerifyHeaders is similar to VerifyHeader, but verifies a batch of headers
	// concurrently. The method returns a quit channel to abort the operations and
	// a results channel to retrieve the async verifications (the order is that of
	// the input slice).
	VerifyHeaders(chain ChainHeaderReader, headers []*types.Header) (chan<- struct{}, <-chan error)

	// VerifyUncles verifies that the given block's uncles conform to the consensus
	// rules of a given engine.
	VerifyUncles(chain ChainReader, block *types.Block) error

	// Prepare initializes the consensus fields of a block header according to the
	// rules of a particular engine. The changes are executed inline.
	Prepare(chain ChainHeaderReader, header *types.Header) error

	// Finalize runs any post-transaction state modifications (e.g. block rewards
	// or process withdrawals) but does not assemble the block.
	// receipts and usedGas are in/out parameters: the caller initialises them with
	// the user-transaction totals and the engine appends any engine-generated
	// (system) receipts and increments gas accordingly.
	//
	// Note: The state database might be updated to reflect any consensus rules
	// that happen at finalization (e.g. block rewards).
	//
	// An error means the block is invalid: an engine whose finalization runs
	// transactions the block has to carry (clique's system transactions) rejects
	// a block that leaves one out or carries one it does not owe.
	Finalize(chain ChainHeaderReader, header *types.Header, state vm.StateDB, body *types.Body, receipts *types.Receipts, usedGas *uint64) error

	// FinalizeAndAssemble runs any post-transaction state modifications (e.g. block
	// rewards or process withdrawals) and assembles the final block.
	//
	// The receipts are returned as well as the block, because an engine may append
	// system transactions of its own here -- clique does, at a hard fork and at a
	// span boundary. Those transactions and their receipts are committed to the
	// block's ReceiptHash, so the caller has to persist the returned slice rather
	// than the one it passed in, or a node that mines such a block stores fewer
	// receipts than the block claims to have. The returned slice is the passed-in
	// one when the engine appends nothing.
	FinalizeAndAssemble(ctx context.Context, chain ChainHeaderReader, header *types.Header, state *state.StateDB, body *types.Body, receipts []*types.Receipt) (*types.Block, []*types.Receipt, error)

	// Seal generates a new sealing request for the given input block and pushes
	// the result into the given channel.
	//
	// Note, the method returns immediately and will send the result async. More
	// than one result may also be returned depending on the consensus algorithm.
	Seal(chain ChainHeaderReader, block *types.Block, results chan<- *types.Block, stop <-chan struct{}) error

	// SealHash returns the hash of a block prior to it being sealed.
	SealHash(header *types.Header) common.Hash

	// CalcDifficulty is the difficulty adjustment algorithm. It returns the difficulty
	// that a new block should have.
	CalcDifficulty(chain ChainHeaderReader, time uint64, parent *types.Header) *big.Int

	// Close terminates any background threads maintained by the consensus engine.
	Close() error
}

// PoSA is the BKC extension of Engine that exposes system-transaction helpers
// needed by the state processor and miner during Chaophraya-active blocks.
type PoSA interface {
	Engine

	// IsSystemTransaction returns true if the given tx is a zero-gas coinbase→system-contract
	// transaction injected by the engine (stake reward, slash, span-commit).
	IsSystemTransaction(tx *types.Transaction, header *types.Header, chain ChainHeaderReader) (bool, error)

	// IsCoinbaseSystemCall returns true if the given tx is a user transaction of the
	// block's coinbase calling a function kept for system transactions. A block
	// carrying one is invalid.
	IsCoinbaseSystemCall(tx *types.Transaction, header *types.Header, chain ChainHeaderReader) bool

	// IsInturn reports whether the given signer should produce the current header in-turn.
	IsInturn(chain ChainHeaderReader, header *types.Header, signer common.Address) bool
}

// EIP1559Params carries the on-chain configurable EIP-1559 parameters.
type EIP1559Params struct {
	ElasticityMultiplier     uint64
	BaseFee                  *big.Int
	BaseFeeChangeDenominator uint64
}

// EIP1559Config is implemented by consensus engines that source their EIP-1559
// parameters from on-chain governance (e.g. the StakeManagerV4 contract)
// instead of hardcoded chain-config constants.
type EIP1559Config interface {
	EIP1559Config(chain ChainHeaderReader, parent *types.Header) (*EIP1559Params, error)
}

// BaseFeeFloorReader is implemented by engines whose base fee floor is set by
// on-chain governance. NextBaseFeeFloor returns the floor the child of parent is
// priced with; ok is false when it cannot be read (no state at parent, no
// governance contract), and the caller has to fall back on what it knows.
type BaseFeeFloorReader interface {
	NextBaseFeeFloor(chain ChainHeaderReader, parent *types.Header) (floor *big.Int, ok bool)
}

// EIP1559ParamsReader is BaseFeeFloorReader for all the KIP-1559 parameters:
// NextEIP1559Params returns the ones the child of parent is priced with; ok is
// false when they cannot all be read, and the caller has to fall back on what it
// knows.
type EIP1559ParamsReader interface {
	NextEIP1559Params(chain ChainHeaderReader, parent *types.Header) (params *EIP1559Params, ok bool)
}

// StateHeaderVerifier is implemented by consensus engines whose headers carry
// fields taken from state, such as a validator set or governed EIP-1559
// parameters. Those can only be checked once the parent has been executed,
// which header verification cannot rely on: it runs ahead of execution on
// batched imports and with no state at all on header-only sync. The block
// validator calls this after the parent is in the chain.
type StateHeaderVerifier interface {
	// VerifyHeaderState checks the header's state-derived fields against the
	// state at the parent. It errors if that cannot be read, rather than
	// accepting the header's own claim.
	VerifyHeaderState(chain ChainHeaderReader, header *types.Header) error
}
