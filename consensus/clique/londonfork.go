package clique

import (
	"context"

	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/clique/ctypes"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/systemcontracts"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

// initializeLondonContract seeds the KIP-1559 parameters at the London fork.
//
// It runs as a system transaction signed by the block producer, so the
// activation lands in the block with a receipt and a KIP1559Initialized log. A
// bare EVM message would leave no trace for an indexer, since a fork is applied
// by the client and never shows up as a user transaction.
//
// The StakeManagerV4 bytecode the call lands in is installed separately, by
// ApplyUpgrades at the top of Finalize and FinalizeAndAssemble.
// That has to have happened already when this runs.
func (c *Clique) initializeLondonContract(state *state.StateDB, header *types.Header, chain ctypes.ChainContext,
	txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool, snap *Snapshot,
) error {
	return c.contractClient.InitKIP1559Params(snap.SystemContracts.StakeManager, state, header, chain,
		txs, receipts, receivedTxs, usedGas, mining)
}

// londonUpgradeContext supplies the system-contract addresses that the London
// entry of the upgrade registry writes bytecode to.
//
// BSC can name its equivalents as package constants; on BKC they are per-network
// and StakeManagerStorage has to be read off StakeManager with an eth_call. The
// registry call itself is unconditional on every block, so the read is gated on
// the one block that can consume it.
func (c *Clique) londonUpgradeContext(chain consensus.ChainHeaderReader, header, parent *types.Header, snap *Snapshot) systemcontracts.UpgradeContext {
	if !c.config.IsOnLondon(header.Number, parent.Time, header.Time) {
		return systemcontracts.UpgradeContext{}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stakeManagerStorage, err := c.contractClient.GetStakeManagerStorage(ctx, header)
	if err != nil {
		log.Error("London: failed to read StakeManagerStorage", "number", header.Number, "err", err)
		return systemcontracts.UpgradeContext{}
	}
	log.Info("⭐️ London Started", "number", header.Number,
		"stakeManager", snap.SystemContracts.StakeManager, "stakeManagerStorage", stakeManagerStorage)
	return systemcontracts.UpgradeContext{
		StakeManager:        snap.SystemContracts.StakeManager,
		StakeManagerStorage: stakeManagerStorage,
	}
}
