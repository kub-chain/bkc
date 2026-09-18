// Copyright 2026 The go-ethereum Authors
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

// Package systemcontracts installs and upgrades the contracts the protocol
// itself calls, as opposed to contracts deployed by a transaction.
package systemcontracts

import (
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
)

// UpgradeConfig is one contract installed or replaced by an upgrade.
//
// Reason documents why the contract exists, and is only used in logs. Code is
// taken from params rather than pasted in as a hex literal so it cannot drift
// from what core/genesis.go installs for a chain that starts with the fork
// already active.
type UpgradeConfig struct {
	Reason       string
	ContractAddr common.Address
	Code         []byte
}

// Upgrade is the set of contracts one hard fork installs.
//
// IsOnFork reports whether the given block is the fork's boundary block, i.e.
// the first block at or after the fork. It is written as a method expression
// (params.ChainConfig).IsOnXxx, so adding a fork here needs no other change in
// this package.
type Upgrade struct {
	UpgradeName string
	IsOnFork    func(c *params.ChainConfig, blockNumber *big.Int, lastBlockTime uint64, blockTime uint64) bool
	Configs     []UpgradeConfig
}

// upgrades lists every hard fork that installs system contracts, oldest first.
// Adding a fork is one entry here; the dispatcher below needs no change.
var upgrades = []Upgrade{
	{
		UpgradeName: "prague",
		IsOnFork:    (*params.ChainConfig).IsOnPrague,
		// Only EIP-2935 is installed. It is the one Prague system contract that is
		// internal to the execution layer: the client writes the parent hash into
		// it every block and any contract can read it back.
		Configs: []UpgradeConfig{
			{"EIP-2935 block hash history, last 8191 blocks", params.HistoryStorageAddress, params.HistoryStorageCode},
		},
	},
}

// TryUpdateBuildInSystemContract applies every system-contract upgrade whose
// fork boundary is the given block, and does nothing on every other block.
//
// core/genesis.go installs these contracts only in the genesis allocation, which
// runs at block 0. A chain that was already running before a fork was scheduled
// therefore has none of them, and re-running `geth init` on a live datadir
// cannot add them either -- it only rewrites the chain config.
//
// The failure this prevents is silent: a call to an address with no code
// succeeds and returns nothing, so ProcessParentBlockHash appears to run every
// block while recording nothing, and EIP-2935 quietly does not work.
//
// Call this at the start of block processing, before the pre-execution system
// calls: ProcessParentBlockHash calls into the history contract on the very
// block the fork activates, so installing at the end of the block (in the
// consensus engine's Finalize) would leave that first call writing into an empty
// account.
//
// Both the import path (state_processor.Process) and the mining path
// (miner.prepareWork) must call this, or they compute different state roots and
// every sealed block is rejected as "invalid merkle root".
func TryUpdateBuildInSystemContract(config *params.ChainConfig, blockNumber *big.Int, lastBlockTime uint64, blockTime uint64, statedb vm.StateDB) {
	upgradeBuildInSystemContract(config, blockNumber, lastBlockTime, blockTime, statedb)
}

// upgradeBuildInSystemContract walks the upgrade table and applies the ones
// whose fork activates on this block.
func upgradeBuildInSystemContract(config *params.ChainConfig, blockNumber *big.Int, lastBlockTime uint64, blockTime uint64, statedb vm.StateDB) {
	if config == nil || blockNumber == nil || statedb == nil {
		return
	}
	for i := range upgrades {
		upgrade := &upgrades[i]
		if upgrade.IsOnFork == nil || !upgrade.IsOnFork(config, blockNumber, lastBlockTime, blockTime) {
			continue
		}
		applySystemContractUpgrade(upgrade, blockNumber, blockTime, statedb)
	}
}

// applySystemContractUpgrade writes one upgrade's contracts into state.
//
// Only code and nonce are written; each contract starts with empty storage and
// fills itself as blocks are produced. The nonce matters: genesis installs these
// with nonce 1, so a node that installs them at the fork must match or the two
// disagree on the state root. Writing the same bytecode over an account that
// already has it is a no-op, so a chain whose genesis already carried these
// contracts is unaffected.
func applySystemContractUpgrade(upgrade *Upgrade, blockNumber *big.Int, blockTime uint64, statedb vm.StateDB) {
	logger := log.New("system-contract-upgrade", upgrade.UpgradeName)
	logger.Info("⭐️ Applying system contract upgrade", "number", blockNumber, "time", blockTime, "contracts", len(upgrade.Configs))

	for _, cfg := range upgrade.Configs {
		statedb.SetCode(cfg.ContractAddr, cfg.Code, tracing.CodeChangeGenesis)
		statedb.SetNonce(cfg.ContractAddr, 1, tracing.NonceChangeNewContract)
		logger.Info("Installed system contract", "address", cfg.ContractAddr, "reason", cfg.Reason)
	}
}
