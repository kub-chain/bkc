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
	"github.com/ethereum/go-ethereum/consensus/clique/hardfork/london"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
)

// UpgradeContext carries the addresses an upgrade needs that params cannot
// supply.
//
// BKC's staking contracts are not fixed at genesis: their addresses are
// announced in the span boundary header's extra-data and reach the engine
// through the snapshot, so only the caller knows them. Ethereum's own system
// contracts have fixed addresses and ignore this.
type UpgradeContext struct {
	StakeManager        common.Address
	StakeManagerStorage common.Address
}

// UpgradeConfig is one contract installed or replaced by an upgrade.
//
// Reason documents why the contract exists, and is only used in logs. Code is
// taken from params rather than pasted in as a hex literal so it cannot drift
// from what core/genesis.go installs for a chain that starts with the fork
// already active.
//
// ContractAddr is for a contract whose address is fixed. AddrFn is for one whose
// address is only known at runtime and wins when both are set; an AddrFn that
// returns the zero address skips that contract, which is what happens when the
// caller could not resolve it.
type UpgradeConfig struct {
	Reason       string
	ContractAddr common.Address
	AddrFn       func(UpgradeContext) common.Address
	Code         []byte
}

// addr resolves the address this config installs to.
func (cfg *UpgradeConfig) addr(ctx UpgradeContext) common.Address {
	if cfg.AddrFn != nil {
		return cfg.AddrFn(ctx)
	}
	return cfg.ContractAddr
}

// Upgrade is the set of contracts one hard fork installs.
//
// IsOnFork reports whether the given block is the fork's boundary block, i.e.
// the first block at or after the fork. It is written as a method expression
// (params.ChainConfig).IsOnXxx, so adding a fork here needs no other change in
// this package.
//
// AtBlockBegin picks where in the block the install runs. Contracts the client
// itself calls before executing transactions must be in place at block begin.
// Contracts that the consensus engine then has to initialise by calling into
// them must instead be installed in Finalize, because the initialising call has
// to run after the new code is in place and inside the same block.
type Upgrade struct {
	UpgradeName  string
	IsOnFork     func(c *params.ChainConfig, blockNumber *big.Int, lastBlockTime uint64, blockTime uint64) bool
	AtBlockBegin bool
	Configs      []UpgradeConfig
}

// upgrades lists every hard fork that installs system contracts, oldest first.
// Adding a fork is one entry here; the dispatcher below needs no change.
var upgrades = []Upgrade{
	{
		UpgradeName:  "zurich",
		IsOnFork:     (*params.ChainConfig).IsOnZurich,
		AtBlockBegin: false,
		// StakeManagerStorage is upgraded in place -- same address as the existing
		// StakeManagerStorageV3 deployment, just new bytecode. V4 is V3 plus the
		// KIP-1559 fields appended at slot 32, the first free slot after V3's own
		// layout ends at slot 31, so all validator and staking storage below that
		// carries over untouched, the same way Basel upgraded V2 to V3.
		//
		// The KIP-1559 fields themselves are not written here. The engine calls the
		// contract's own setters right after this runs; see initKIP1559 in
		// consensus/clique.
		Configs: []UpgradeConfig{
			{
				Reason: "KIP-1559 configurable base fee, elasticity and burn",
				AddrFn: func(ctx UpgradeContext) common.Address { return ctx.StakeManager },
				Code:   london.StakeManagerV4ByteCode,
			},
			{
				Reason: "KIP-1559 parameter storage, appended at slot 32",
				AddrFn: func(ctx UpgradeContext) common.Address { return ctx.StakeManagerStorage },
				Code:   london.StakeManagerStorageV4ByteCode,
			},
		},
	},
	{
		UpgradeName:  "prague",
		IsOnFork:     (*params.ChainConfig).IsOnPrague,
		AtBlockBegin: true,
		// Only EIP-2935 is installed. It is the one Prague system contract that is
		// internal to the execution layer: the client writes the parent hash into
		// it every block and any contract can read it back.
		Configs: []UpgradeConfig{
			{
				Reason:       "EIP-2935 block hash history, last 8191 blocks",
				ContractAddr: params.HistoryStorageAddress,
				Code:         params.HistoryStorageCode,
			},
		},
	},
}

// ApplyUpgrades applies every system-contract upgrade whose fork boundary is
// the given block, and does nothing on every other block.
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
// atBlockBegin says which half of the block is being processed, and only the
// upgrades marked for that half run. Contracts the client calls before executing
// transactions have to be installed at block begin: ProcessParentBlockHash calls
// into the history contract on the very block the fork activates, so installing
// it in Finalize would leave that first call writing into an empty account.
// Contracts the consensus engine initialises by calling into them go the other
// way, and are installed in Finalize so the initialising call can follow in the
// same block.
//
// Every path that builds or replays a block must call this the same way -- the
// import path (state_processor.Process), the mining path (miner.prepareWork),
// and the tracing and state-regeneration paths -- or they compute different
// state roots and every sealed block is rejected as "invalid merkle root".
func ApplyUpgrades(config *params.ChainConfig, blockNumber *big.Int, lastBlockTime uint64, blockTime uint64, statedb vm.StateDB, atBlockBegin bool, ctx UpgradeContext) {
	if config == nil || blockNumber == nil || statedb == nil {
		return
	}
	for i := range upgrades {
		upgrade := &upgrades[i]
		if upgrade.AtBlockBegin != atBlockBegin {
			continue
		}
		if upgrade.IsOnFork == nil || !upgrade.IsOnFork(config, blockNumber, lastBlockTime, blockTime) {
			continue
		}
		applyUpgrade(upgrade, blockNumber, blockTime, statedb, ctx)
	}
}

// applyUpgrade writes one upgrade's contracts into state.
//
// Only code and nonce are written; each contract starts from the storage it
// already had. For a contract that did not exist before, that is an empty
// account it fills in as blocks are produced; for one upgraded in place, it is
// the previous version's storage, which the new layout must be compatible with.
//
// The nonce matters: genesis installs these with nonce 1, so a node that
// installs them at the fork must match or the two disagree on the state root.
// Writing the same bytecode over an account that already has it is a no-op, so
// a chain whose genesis already carried these contracts is unaffected.
func applyUpgrade(upgrade *Upgrade, blockNumber *big.Int, blockTime uint64, statedb vm.StateDB, ctx UpgradeContext) {
	logger := log.New("system-contract-upgrade", upgrade.UpgradeName)
	logger.Info("⭐️ Applying system contract upgrade", "number", blockNumber, "time", blockTime, "contracts", len(upgrade.Configs))

	for i := range upgrade.Configs {
		cfg := &upgrade.Configs[i]
		addr := cfg.addr(ctx)
		if addr == (common.Address{}) {
			logger.Error("Skipping system contract with no address", "reason", cfg.Reason)
			continue
		}
		statedb.SetCode(addr, cfg.Code, tracing.CodeChangeGenesis)
		// Only a contract this fork brings into existence gets the genesis nonce of
		// 1. One upgraded in place keeps whatever nonce it has already reached --
		// rewinding it would let a later CREATE from that account recompute an
		// address that already holds code, which reverts with
		// ErrContractAddressCollision from then on. The older BKC hard forks that
		// replace this same bytecode (Lausanne, Basel, via hardfork.ApplyHardfork)
		// never write the nonce at all for exactly this reason.
		if statedb.GetNonce(addr) == 0 {
			statedb.SetNonce(addr, 1, tracing.NonceChangeNewContract)
		}
		logger.Info("Installed system contract", "address", addr, "reason", cfg.Reason)
	}
}
