// Copyright 2015 The go-ethereum Authors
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
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
)

// EthereumAPI provides PoA/Clique-relevant eth_* methods that upstream geth
// dropped after the merge. Restored to keep tooling (web3.js, ethers.js,
// monitoring scripts) that calls eth_coinbase / eth_mining / eth_hashrate /
// eth_protocolVersion working on BKC.
type EthereumAPI struct {
	e *Ethereum
}

// NewEthereumAPI creates a new Ethereum protocol API.
func NewEthereumAPI(e *Ethereum) *EthereumAPI {
	return &EthereumAPI{e}
}

// Etherbase is the address that mining rewards will be sent to.
func (api *EthereumAPI) Etherbase() (common.Address, error) {
	return api.e.Etherbase()
}

// Coinbase is the address that mining rewards will be sent to (alias for Etherbase).
func (api *EthereumAPI) Coinbase() (common.Address, error) {
	return api.Etherbase()
}

// SealerAddress is the address used for signing Clique blocks.
func (api *EthereumAPI) SealerAddress() (common.Address, error) {
	return api.e.SealerAddress()
}

// Hashrate returns the POW hashrate. Always 0 on Clique (proof-of-authority).
func (api *EthereumAPI) Hashrate() hexutil.Uint64 {
	return hexutil.Uint64(api.e.Miner().Hashrate())
}

// Mining returns an indication if this node is currently mining.
func (api *EthereumAPI) Mining() bool {
	return api.e.IsMining()
}

// ProtocolVersion returns the highest eth-protocol version supported by this node.
func (api *EthereumAPI) ProtocolVersion() hexutil.Uint {
	return hexutil.Uint(eth.ProtocolVersions[0])
}
