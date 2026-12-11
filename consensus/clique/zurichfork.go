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

package clique

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/clique/ctypes"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/systemcontracts"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/log"
)

// initializeZurichContract seeds the KIP-1559 parameters at the Zurich fork.
//
// It runs as a system transaction signed by the block producer, so the
// activation lands in the block with a receipt and a KIP1559Initialized log. A
// bare EVM message would leave no trace for an indexer, since a fork is applied
// by the client and never shows up as a user transaction.
//
// The StakeManagerV4 bytecode the call lands in is installed separately, by
// ApplyUpgrades at the top of Finalize and FinalizeAndAssemble.
// That has to have happened already when this runs.
func (c *Clique) initializeZurichContract(state *state.StateDB, header *types.Header, chain ctypes.ChainContext,
	txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool, snap *Snapshot,
) error {
	return c.contractClient.InitKIP1559Params(snap.SystemContracts.StakeManager, state, header, chain,
		txs, receipts, receivedTxs, usedGas, mining)
}

// zurichUpgradeContext supplies the system-contract addresses that the Zurich
// entry of the upgrade registry writes bytecode to.
//
// BSC can name its equivalents as package constants; on BKC they are per-network
// and StakeManagerStorage has to be read off StakeManager with an eth_call. The
// registry call itself is unconditional on every block, so the read is gated on
// the one block that can consume it.
//
// Every failure is returned rather than swallowed. An empty context would make
// applyUpgrade skip the contracts it cannot address and carry on, so the fork
// block would run against the old StakeManager, initKIP1559 would revert into
// bytecode that has no such method, and the only trace would be a log line --
// the caller would see nothing but a wrong state root. The eth_call reads the
// parent block's state, which a pruned node replaying this block may no longer
// have, so this is a reachable failure and not a theoretical one.
func (c *Clique) zurichUpgradeContext(chain consensus.ChainHeaderReader, header, parent *types.Header, snap *Snapshot) (systemcontracts.UpgradeContext, error) {
	if !c.config.IsOnZurich(header.Number, parent.Time, header.Time) {
		return systemcontracts.UpgradeContext{}, nil
	}
	if c.contractClient == nil {
		return systemcontracts.UpgradeContext{}, errors.New("zurich: no contract client to resolve StakeManagerStorage")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stakeManagerStorage, err := c.contractClient.GetStakeManagerStorage(ctx, header, c.getValidatorContract(header))
	if err != nil {
		return systemcontracts.UpgradeContext{}, fmt.Errorf("zurich: failed to read StakeManagerStorage at block %d: %w", header.Number, err)
	}
	// Both addresses are required. The upgrade is one unit: StakeManagerStorageV4
	// appends the KIP-1559 slots and only StakeManagerV4 can write them, so
	// installing either alone leaves the pair wedged.
	if snap.SystemContracts.StakeManager == (common.Address{}) {
		return systemcontracts.UpgradeContext{}, fmt.Errorf("zurich: StakeManager address is zero at block %d", header.Number)
	}
	if stakeManagerStorage == (common.Address{}) {
		return systemcontracts.UpgradeContext{}, fmt.Errorf("zurich: StakeManagerStorage address is zero at block %d", header.Number)
	}
	log.Info("⭐️ Zurich Started", "number", header.Number,
		"stakeManager", snap.SystemContracts.StakeManager, "stakeManagerStorage", stakeManagerStorage)
	c.logZurichActivation(header)
	return systemcontracts.UpgradeContext{
		StakeManager:        snap.SystemContracts.StakeManager,
		StakeManagerStorage: stakeManagerStorage,
	}, nil
}

// logZurichActivation prints the Zurich activation banner, in line with the
// other BKC fork "Started" log lines in this package. It is called from
// zurichUpgradeContext, which only runs on the activation block; that runs from
// Finalize, FinalizeAndAssemble and prepare_system_txs, which may run
// concurrently, so the once-per-process guard is an atomic compare-and-swap. A
// node that restarts already past the fork never sees the activation block, so
// it does not reprint it.
func (c *Clique) logZurichActivation(header *types.Header) {
	if !c.zurichActivationLogged.CompareAndSwap(false, true) {
		return
	}
	for _, line := range strings.Split(zurichActivationBanner, "\n") {
		log.Info(line)
	}
}

// zurichActivationBanner is printed once, on the block that activates the Zurich
// hard fork, so operators get an unmistakable marker in the log that the fork
// went live (mirrors Prysm's merge ASCII art).
const zurichActivationBanner = `
                                                                                   :#                            :#
                                                                                   :%                            :%
                                                                                  -*%@                          -*%@
                                                                                 -+*#@@                        -+*#@@
                                                                                :=+*#%@@                      :=+*#%@@
                                                                               -========-                    -========-
                                                                               .:+%::%+#@                    .:+%::%+#@
                                                                               .:@@::@@#@                    .:@@::@@#@
                                                                               .:@@::@@#@                    .:@@::@@#@
                                                                               .-==--==%@                    .-==--==%@
                                                                             +========+#%@@                +========+#%@@
                                                                             :::.+*.:::#%@@      -%#       :::.+*.:::#%@@
                                                                             :::.@@.:::#%@@    .-=*#@@.    :::.@@.:::#%@@
   -=========- :===    :===  -========:   :===    :=+**+=.   :===    :===    :::.@@.:::#%@@  .-==--==%@    :::.@@.:::#%@@
  .@@@@@@@@@@= #@@#    *@@#  #@@@%%%@@@#  *@@#  =%@@@%@@@@+  *@@%    *@@%    -:=:=:=:=-#%@@ .:-=++*#%@@@@. -:=:=:=:=-#%@@
      :#@@@*  .@@@=    @@@+ :@@@:   +@@@: %@@= +@@@=   +@@@  %@@+    %@@+    ::.+##+.::#%@@.:-==+**#%%@@@@.::.+##+.::#%@@
    :*@@@#:   =@@@.   =@@@: *@@@###%@@@+ =@@@ :@@@=         =@@@@@@@@@@@:    ::.@@@@.::#%@@:::::.*@@*.:::::::.@@@@.::#%@@
   +@@@%-     #@@#    #@@#  %@@%**@@@#   *@@* -@@@-    *##- *@@%====%@@#     ::.@@@@.::#%@@::::::.##.::::::::.@@@@.::#%@@
 -%@@@%*****: +@@@***%@@%: -@@@-  +@@@- .@@@= .%@@%***@@@* .@@@=    @@@+     -:=:=:=:=-#%@@:::::.@@@@.:::::-:=:=:=:=-#%@@
:##########*   =*#%%%#*=   =##*    *##+ -##*    +#%%%%#+:  -###.   -###:     ----------*#%@--------------------------*#%@
 ~~ ~  ~~ ~  ~~ ~  ~~ ~  ~~ ~  ~~ ~  ~~ ~  ~~ ~  ~~ ~  ~~ ~  ~~ ~  ~~ ~   ~~ ~.:-::-:.~=*#~ ~.:-=+*#%%:.~ ~ ~.:-::-:.~=*#
         =##*    -##*     =####     =########*-  -#######*-    *########=  :+#%%%%#+:   =########*-  :###.  :*###-
         #@@*    #@@#    =@@@@@=    #@@#***%@@@- *@@%###@@@%  =@@@######-.#@@@#**#@@@=  #@@%***%@@@- +@@# -#@@@+.
        :@@@*====@@@=   +@@#+@@#   :@@@-   +@@@- @@@+   -@@@- *@@%-----  #@@#.    #@@% :@@@=   +@@@- %@@#%@@@+
        +@@@@@@@@@@@   *@@# :@@@:  +@@@@@@@@@%= -@@@:   =@@@: @@@@@@@@% -@@@-     %@@# +@@@@@@@@@%= -@@@@@@@@-
        %@@*    #@@* .#@@@@%%@@@*  #@@*==*@@%:  *@@#  :=@@@* =@@@-::::: -@@@+   :*@@%: #@@#==*@@%:  *@@@+:*@@@-
       -@@@-   .@@@-.#@@#====*@@@ :@@@:  :@@@*  %@@@%@@@@%=  #@@#        *@@@@%%@@@*: :@@@-  :@@@*  %@@+   #@@@-
       :===    :=== -===     :===::===    -=== .========:    ===:         .=+***+-    :===    -=== .===:    ===-
`
