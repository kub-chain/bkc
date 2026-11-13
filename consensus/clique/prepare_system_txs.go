package clique

import (
	"errors"

	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/systemcontracts"
	"github.com/ethereum/go-ethereum/core/types"
)

// PrepareSystemTxs makes the state changes Finalize makes before a block's
// system txs: on a fork block, the contracts Lausanne, London and Basel install.
// Block processing makes them after the user txs. Tracing replays a block
// without Finalize, so it calls this before the first system tx; otherwise
// initialSuperNode (Basel) and initKIP1559 (London) run against the old code
// and revert, while their receipts say they succeeded.
//
// Same order and same helpers as Finalize. The contract client keeps the head's
// validator contract: every fork block comes after ChaophrayaBangkok.
func (c *Clique) PrepareSystemTxs(chain consensus.ChainHeaderReader, header *types.Header, statedb *state.StateDB) error {
	if !chain.Config().IsChaophraya(header.Number) || c.contractClient == nil {
		return nil
	}
	snap, err := c.snapshot(chain, header.Number.Uint64()-1, header.ParentHash, nil)
	if err != nil {
		return err
	}
	if c.config.IsLausanne(header.Number) && header.Number.Cmp(c.config.LausanneBlock) == 0 {
		if err := c.applyLausanneHardfork(header, statedb, snap.SystemContracts.StakeManager, snap.SystemContracts.SlashManager); err != nil {
			return err
		}
	}
	parent := chain.GetHeader(header.ParentHash, header.Number.Uint64()-1)
	if parent == nil {
		return errors.New("prepare system txs: parent not found")
	}
	upgradeCtx, err := c.zurichUpgradeContext(chain, header, parent, snap)
	if err != nil {
		return err
	}
	systemcontracts.ApplyUpgrades(c.config, header.Number, parent.Time, header.Time, statedb, false, upgradeCtx)
	if c.config.IsBasel(header.Number) && header.Number.Cmp(c.config.BaselBlock.Block) == 0 {
		if _, _, err := c.applyBaselHardfork(header, statedb, snap.SystemContracts.StakeManager, snap.SystemContracts.SlashManager); err != nil {
			return err
		}
	}
	return nil
}
