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

package core

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/misc"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/systemcontracts"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/internal/telemetry"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// StateProcessor is a basic Processor, which takes care of transitioning
// state from one point to another.
//
// StateProcessor implements Processor.
type StateProcessor struct {
	chain ChainContext // Chain context interface
}

// NewStateProcessor initialises a new StateProcessor.
func NewStateProcessor(chain ChainContext) *StateProcessor {
	return &StateProcessor{
		chain: chain,
	}
}

// chainConfig returns the chain configuration.
func (p *StateProcessor) chainConfig() *params.ChainConfig {
	return p.chain.Config()
}

// Process processes the state changes according to the Ethereum rules by running
// the transaction messages using the statedb and applying any rewards to both
// the processor (coinbase) and any included uncles.
//
// Process returns the receipts and logs accumulated during the process and
// returns the amount of gas that was used in the process. If any of the
// transactions failed to execute due to insufficient gas it will return an error.
func (p *StateProcessor) Process(ctx context.Context, block *types.Block, statedb *state.StateDB, cfg vm.Config) (*ProcessResult, error) {
	var (
		config      = p.chainConfig()
		receipts    types.Receipts
		header      = block.Header()
		blockHash   = block.Hash()
		blockNumber = block.Number()
		allLogs     []*types.Log
		gp          = NewGasPool(block.GasLimit())
		systemTxs   types.Transactions
	)
	var tracingStateDB = vm.StateDB(statedb)
	if hooks := cfg.Tracer; hooks != nil {
		tracingStateDB = state.NewHookedState(statedb, hooks)
	}

	// Mutate the block and state according to any hard-fork specs
	if config.DAOForkSupport && config.DAOForkBlock != nil && config.DAOForkBlock.Cmp(block.Number()) == 0 {
		misc.ApplyDAOHardFork(tracingStateDB)
	}
	var (
		context vm.BlockContext
		signer  = types.MakeSigner(config, header.Number, header.Time)
	)

	// Install the Cancun/Prague system contracts on the fork boundary block. This
	// has to happen before the pre-execution system calls below: the very first
	// Prague block calls into the history contract, and an account with no code
	// would swallow that call silently.
	lastBlock := p.chain.GetHeaderByHash(block.ParentHash())
	if lastBlock == nil {
		return nil, errors.New("could not get parent block")
	}
	systemcontracts.ApplyUpgrades(config, block.Number(), lastBlock.Time, block.Time(), tracingStateDB, true, systemcontracts.UpgradeContext{})

	// Apply pre-execution system calls.
	context = NewEVMBlockContext(header, p.chain, nil)
	evm := vm.NewEVM(context, tracingStateDB, config, cfg)

	// EIP-2935 / UBT: store the parent block hash in the history storage contract.
	// Kept on clique: the contract is EL-internal and does not require a beacon CL.
	if config.IsPrague(block.Number(), block.Time()) || config.IsUBT(block.Number(), block.Time()) {
		ProcessParentBlockHash(block.ParentHash(), evm)
	}

	// Iterate over and process the individual transactions
	for i, tx := range block.Transactions() {
		if config.ChaophrayaBlock != nil && config.IsChaophraya(blockNumber) {
			if posa, ok := p.chain.Engine().(consensus.PoSA); ok {
				isSystemTx, _ := posa.IsSystemTransaction(tx, block.Header(), p.chain)
				if isSystemTx {
					systemTxs = append(systemTxs, tx)
					continue
				}
				// System txs run in Finalize after all user txs, and their receipts are
				// appended last. Receipts are matched to txs by position, so the body must
				// list system txs last too. Enforced from Zurich: blocks before it were
				// accepted in either order.
				if len(systemTxs) > 0 && config.IsZurich(blockNumber) {
					return nil, fmt.Errorf("%w: tx %d [%v] follows system tx %v", ErrSystemTxNotLast, i, tx.Hash().Hex(), systemTxs[0].Hash().Hex())
				}
			}
		}
		msg, err := TransactionToMessage(tx, signer, header.BaseFee)
		if err != nil {
			return nil, fmt.Errorf("could not apply tx %d [%v]: %w", i, tx.Hash().Hex(), err)
		}
		statedb.SetTxContext(tx.Hash(), i)
		_, _, spanEnd := telemetry.StartSpan(ctx, "core.ApplyTransactionWithEVM",
			telemetry.StringAttribute("tx.hash", tx.Hash().Hex()),
			telemetry.Int64Attribute("tx.index", int64(i)),
		)

		receipt, err := ApplyTransactionWithEVM(msg, gp, statedb, blockNumber, blockHash, context.Time, tx, evm)
		if err != nil {
			spanEnd(&err)
			return nil, fmt.Errorf("could not apply tx %d [%v]: %w", i, tx.Hash().Hex(), err)
		}
		receipts = append(receipts, receipt)
		allLogs = append(allLogs, receipt.Logs...)
		spanEnd(nil)
	}
	// Finalize the block, applying any consensus engine specific extras (e.g. block rewards).
	// Pass the underlying statedb (not tracingStateDB) so PoSA system-tx contract calls
	// can type-assert to *state.StateDB.
	// receipts and totalGas are passed as in/out parameters: Finalize appends any
	// system-tx receipts and accumulates their gas so ProcessResult totals match the
	// block header (bloom, GasUsed).
	totalGas := gp.Used()
	userReceipts := len(receipts)
	if err := p.chain.Engine().Finalize(p.chain, header, statedb, block.Body(), &receipts, &totalGas); err != nil {
		return nil, err
	}

	// The system txs' logs (DistributeRewards, CommitSpan, Burned, ...) belong to
	// the block like any other: the chain sends Logs to log subscribers, so
	// without them eth_subscribe("logs") misses logs eth_getLogs returns.
	for _, receipt := range receipts[userReceipts:] {
		allLogs = append(allLogs, receipt.Logs...)
	}
	return &ProcessResult{
		Receipts: receipts,
		Requests: nil, // Clique has no beacon CL; EIP-6110/7002/7251 requests are never collected
		Logs:     allLogs,
		GasUsed:  totalGas,
	}, nil
}

// ApplyTransactionWithEVM attempts to apply a transaction to the given state database
// and uses the input parameters for its environment similar to ApplyTransaction. However,
// this method takes an already created EVM instance as input.
func ApplyTransactionWithEVM(msg *Message, gp *GasPool, statedb *state.StateDB, blockNumber *big.Int, blockHash common.Hash, blockTime uint64, tx *types.Transaction, evm *vm.EVM) (receipt *types.Receipt, err error) {
	if hooks := evm.Config.Tracer; hooks != nil {
		if hooks.OnTxStart != nil {
			hooks.OnTxStart(evm.GetVMContext(), tx, msg.From)
		}
		if hooks.OnTxEnd != nil {
			defer func() { hooks.OnTxEnd(receipt, err) }()
		}
	}
	// Apply the transaction to the current state (included in the env).
	result, err := ApplyMessage(evm, msg, gp)
	if err != nil {
		return nil, err
	}
	// Update the state with pending changes.
	var root []byte
	if evm.ChainConfig().IsByzantium(blockNumber) {
		evm.StateDB.Finalise(true)
	} else {
		root = statedb.IntermediateRoot(evm.ChainConfig().IsEIP158(blockNumber)).Bytes()
	}
	// Merge the tx-local access event into the "block-local" one, in order to collect
	// all values, so that the witness can be built.
	if statedb.Database().Type().Is(state.TypeUBT) {
		statedb.AccessEvents().Merge(evm.AccessEvents)
	}
	return MakeReceipt(evm, result, statedb, blockNumber, blockHash, blockTime, tx, gp.CumulativeUsed(), root), nil
}

// MakeReceipt generates the receipt object for a transaction given its execution result.
func MakeReceipt(evm *vm.EVM, result *ExecutionResult, statedb *state.StateDB, blockNumber *big.Int, blockHash common.Hash, blockTime uint64, tx *types.Transaction, cumulativeGas uint64, root []byte) *types.Receipt {
	// Create a new receipt for the transaction, storing the intermediate root
	// and gas used by the tx.
	//
	// The cumulative gas used equals the sum of gasUsed across all preceding
	// txs with refunded gas deducted.
	receipt := &types.Receipt{Type: tx.Type(), PostState: root, CumulativeGasUsed: cumulativeGas}
	if result.Failed() {
		receipt.Status = types.ReceiptStatusFailed
	} else {
		receipt.Status = types.ReceiptStatusSuccessful
	}
	receipt.TxHash = tx.Hash()

	// GasUsed = max(tx_gas_used - gas_refund, calldata_floor_gas_cost), unchanged
	// in the Amsterdam fork.
	receipt.GasUsed = result.UsedGas

	if tx.Type() == types.BlobTxType {
		receipt.BlobGasUsed = uint64(len(tx.BlobHashes()) * params.BlobTxBlobGasPerBlob)
		receipt.BlobGasPrice = evm.Context.BlobBaseFee
	}

	// If the transaction created a contract, store the creation address in the receipt.
	if tx.To() == nil {
		receipt.ContractAddress = crypto.CreateAddress(evm.TxContext.Origin, tx.Nonce())
	}

	// Set the receipt logs and create the bloom filter.
	receipt.Logs = statedb.GetLogs(tx.Hash(), blockNumber.Uint64(), blockHash, blockTime)
	receipt.Bloom = types.CreateBloom(receipt)
	receipt.BlockHash = blockHash
	receipt.BlockNumber = blockNumber
	receipt.TransactionIndex = uint(statedb.TxIndex())
	return receipt
}

// ApplyTransaction attempts to apply a transaction to the given state database
// and uses the input parameters for its environment. It returns the receipt
// for the transaction and an error if the transaction failed,
// indicating the block was invalid.
func ApplyTransaction(evm *vm.EVM, gp *GasPool, statedb *state.StateDB, header *types.Header, tx *types.Transaction) (*types.Receipt, error) {
	msg, err := TransactionToMessage(tx, types.MakeSigner(evm.ChainConfig(), header.Number, header.Time), header.BaseFee)
	if err != nil {
		return nil, err
	}
	// Create a new context to be used in the EVM environment
	return ApplyTransactionWithEVM(msg, gp, statedb, header.Number, header.Hash(), header.Time, tx, evm)
}

// ProcessBeaconBlockRoot applies the EIP-4788 system call to the beacon block root
// contract. This method is exported to be used in tests.
func ProcessBeaconBlockRoot(beaconRoot common.Hash, evm *vm.EVM) {
	if tracer := evm.Config.Tracer; tracer != nil {
		onSystemCallStart(tracer, evm.GetVMContext())
		if tracer.OnSystemCallEnd != nil {
			defer tracer.OnSystemCallEnd()
		}
	}
	msg := &Message{
		From:      params.SystemAddress,
		GasLimit:  30_000_000,
		GasPrice:  common.Big0,
		GasFeeCap: common.Big0,
		GasTipCap: common.Big0,
		To:        &params.BeaconRootsAddress,
		Data:      beaconRoot[:],
	}
	evm.SetTxContext(NewEVMTxContext(msg))
	evm.StateDB.AddAddressToAccessList(params.BeaconRootsAddress)
	_, _, _ = evm.Call(msg.From, *msg.To, msg.Data, vm.NewGasBudget(30_000_000), common.U2560)
	if evm.StateDB.AccessEvents() != nil {
		evm.StateDB.AccessEvents().Merge(evm.AccessEvents)
	}
	evm.StateDB.Finalise(true)
}

// ProcessParentBlockHash stores the parent block hash in the history storage contract
// as per EIP-2935/7709.
func ProcessParentBlockHash(prevHash common.Hash, evm *vm.EVM) {
	if tracer := evm.Config.Tracer; tracer != nil {
		onSystemCallStart(tracer, evm.GetVMContext())
		if tracer.OnSystemCallEnd != nil {
			defer tracer.OnSystemCallEnd()
		}
	}
	msg := &Message{
		From:      params.SystemAddress,
		GasLimit:  30_000_000,
		GasPrice:  common.Big0,
		GasFeeCap: common.Big0,
		GasTipCap: common.Big0,
		To:        &params.HistoryStorageAddress,
		Data:      prevHash.Bytes(),
	}
	evm.SetTxContext(NewEVMTxContext(msg))
	evm.StateDB.AddAddressToAccessList(params.HistoryStorageAddress)
	_, _, err := evm.Call(msg.From, *msg.To, msg.Data, vm.NewGasBudget(30_000_000), common.U2560)
	if err != nil {
		panic(err)
	}
	if evm.StateDB.AccessEvents() != nil {
		evm.StateDB.AccessEvents().Merge(evm.AccessEvents)
	}
	evm.StateDB.Finalise(true)
}

// ProcessWithdrawalQueue calls the EIP-7002 withdrawal queue contract.
// It returns the opaque request data returned by the contract.
func ProcessWithdrawalQueue(requests *[][]byte, evm *vm.EVM) error {
	return processRequestsSystemCall(requests, evm, 0x01, params.WithdrawalQueueAddress)
}

// ProcessConsolidationQueue calls the EIP-7251 consolidation queue contract.
// It returns the opaque request data returned by the contract.
func ProcessConsolidationQueue(requests *[][]byte, evm *vm.EVM) error {
	return processRequestsSystemCall(requests, evm, 0x02, params.ConsolidationQueueAddress)
}

func processRequestsSystemCall(requests *[][]byte, evm *vm.EVM, requestType byte, addr common.Address) error {
	if tracer := evm.Config.Tracer; tracer != nil {
		onSystemCallStart(tracer, evm.GetVMContext())
		if tracer.OnSystemCallEnd != nil {
			defer tracer.OnSystemCallEnd()
		}
	}
	msg := &Message{
		From:      params.SystemAddress,
		GasLimit:  30_000_000,
		GasPrice:  common.Big0,
		GasFeeCap: common.Big0,
		GasTipCap: common.Big0,
		To:        &addr,
	}
	evm.SetTxContext(NewEVMTxContext(msg))
	evm.StateDB.AddAddressToAccessList(addr)
	ret, _, err := evm.Call(msg.From, *msg.To, msg.Data, vm.NewGasBudget(30_000_000), common.U2560)
	if evm.StateDB.AccessEvents() != nil {
		evm.StateDB.AccessEvents().Merge(evm.AccessEvents)
	}
	evm.StateDB.Finalise(true)
	if err != nil {
		return fmt.Errorf("system call failed to execute: %v", err)
	}
	if len(ret) == 0 {
		return nil // skip empty output
	}
	// Append prefixed requestsData to the requests list.
	requestsData := make([]byte, len(ret)+1)
	requestsData[0] = requestType
	copy(requestsData[1:], ret)
	*requests = append(*requests, requestsData)
	return nil
}

var depositTopic = common.HexToHash("0x649bbc62d0e31342afea4e5cd82d4049e7e1ee912fc0889aa790803be39038c5")

// ParseDepositLogs extracts the EIP-6110 deposit values from logs emitted by
// BeaconDepositContract.
func ParseDepositLogs(requests *[][]byte, logs []*types.Log, config *params.ChainConfig) error {
	deposits := make([]byte, 1) // note: first byte is 0x00 (== deposit request type)
	for _, log := range logs {
		if log.Address == config.DepositContractAddress && len(log.Topics) > 0 && log.Topics[0] == depositTopic {
			request, err := types.DepositLogToRequest(log.Data)
			if err != nil {
				return fmt.Errorf("unable to parse deposit data: %v", err)
			}
			deposits = append(deposits, request...)
		}
	}
	if len(deposits) > 1 {
		*requests = append(*requests, deposits)
	}
	return nil
}

func onSystemCallStart(tracer *tracing.Hooks, ctx *tracing.VMContext) {
	if tracer.OnSystemCallStartV2 != nil {
		tracer.OnSystemCallStartV2(ctx)
	} else if tracer.OnSystemCallStart != nil {
		tracer.OnSystemCallStart()
	}
}

// IsPoSASystemTx reports whether tx is a system transaction of the block with
// the given header, as the consensus engine decides it. Only PoSA engines
// (clique after Chaophraya) have system transactions.
func IsPoSASystemTx(engine consensus.Engine, chain consensus.ChainHeaderReader, tx *types.Transaction, header *types.Header) bool {
	if !chain.Config().IsChaophraya(header.Number) {
		return false
	}
	posa, ok := engine.(consensus.PoSA)
	if !ok {
		return false
	}
	isSystem, _ := posa.IsSystemTransaction(tx, header, chain)
	return isSystem
}

// PreparePoSASystemTxs makes the state changes the engine makes before a
// block's system txs (on a fork block: the contracts it installs). Replays
// that run system txs outside Finalize call it once, before the first one.
func PreparePoSASystemTxs(engine consensus.Engine, chain consensus.ChainHeaderReader, header *types.Header, statedb *state.StateDB) error {
	p, ok := engine.(interface {
		PrepareSystemTxs(consensus.ChainHeaderReader, *types.Header, *state.StateDB) error
	})
	if !ok {
		return nil
	}
	return p.PrepareSystemTxs(chain, header, statedb)
}

// ApplySystemTx re-executes a PoSA system transaction the way the consensus
// engine executes it when it imports the block
// (consensus/clique/contract.ContractClient.applyTransaction), so re-execution
// paths such as the tracers reach the same state, gas and logs. ApplyMessage
// does not fit: a system tx is not a user transaction.
//
//   - It carries gas 2^63-1. EIP-7825 (Osaka) caps a user tx at 2^24, and the
//     engine never applies that cap to system txs, so ApplyMessage refuses them.
//   - It pays no intrinsic gas and no fee, and its nonce is bumped after the call.
//   - The fees the block collected at consensus.SystemAddress are moved to the
//     coinbase first when tx carries value, as Clique.distributeIncoming does
//     right before distributeReward.
//
// The tracer hooks of the EVM, if any, see OnTxStart / OnTxEnd like for any tx.
func ApplySystemTx(evm *vm.EVM, statedb *state.StateDB, tx *types.Transaction, from common.Address,
	blockNumber *big.Int, blockHash common.Hash, blockTime uint64) (receipt *types.Receipt, err error) {
	if tx.To() == nil {
		return nil, errors.New("system transaction without recipient")
	}
	sdb := evm.StateDB // the hooked state when tracing, so balance and nonce changes are reported
	coinbase := evm.Context.Coinbase
	// The engine only recognises a system tx signed by the block's coinbase, and
	// the drain below funds exactly that account. Re-check it here so a caller
	// that misidentifies a tx cannot move the fees to one account and spend
	// them from another.
	if from != coinbase {
		return nil, fmt.Errorf("system transaction sender %x is not the block coinbase %x", from, coinbase)
	}
	if hooks := evm.Config.Tracer; hooks != nil {
		if hooks.OnTxStart != nil {
			hooks.OnTxStart(evm.GetVMContext(), tx, from)
		}
		if hooks.OnTxEnd != nil {
			defer func() { hooks.OnTxEnd(receipt, err) }()
		}
	}
	// Only the reward distribution carries value (the drained fees); the
	// engine drains right before it, not before commitSpan or slash.
	if bal := sdb.GetBalance(consensus.SystemAddress); tx.Value().Sign() > 0 && bal.Sign() > 0 {
		bal = new(uint256.Int).Set(bal)
		sdb.SubBalance(consensus.SystemAddress, bal, tracing.BalanceChangeUnspecified)
		sdb.AddBalance(coinbase, bal, tracing.BalanceIncreaseRewardTransactionFee)
	}
	rules := evm.ChainConfig().Rules(blockNumber, false, blockTime)
	statedb.Prepare(rules, from, coinbase, tx.To(), vm.ActivePrecompiles(rules), nil)
	evm.SetTxContext(vm.TxContext{Origin: from, GasPrice: new(uint256.Int)})

	value, overflow := uint256.FromBig(tx.Value())
	if overflow {
		return nil, errors.New("system transaction value overflows uint256")
	}
	nonce := sdb.GetNonce(from)
	budget := vm.NewGasBudget(tx.Gas())
	_, left, err := evm.Call(from, *tx.To(), tx.Data(), budget, value)
	if err != nil {
		// The engine rejects a block whose system tx fails, so a canonical
		// block never gets here.
		return nil, err
	}
	sdb.SetNonce(from, nonce+1, tracing.NonceChangeUnspecified)

	// Settle the state the way contract.applyTransaction does after each system
	// tx, so an account the call emptied is gone for the next tx in the block.
	var root []byte
	if evm.ChainConfig().IsByzantium(blockNumber) {
		sdb.Finalise(true)
	} else {
		root = statedb.IntermediateRoot(evm.ChainConfig().IsEIP158(blockNumber)).Bytes()
	}
	gasUsed := left.Used(budget)
	receipt = &types.Receipt{
		Type:              tx.Type(),
		PostState:         root,
		Status:            types.ReceiptStatusSuccessful,
		CumulativeGasUsed: gasUsed,
		TxHash:            tx.Hash(),
		GasUsed:           gasUsed,
		Logs:              statedb.GetLogs(tx.Hash(), blockNumber.Uint64(), blockHash, blockTime),
		BlockHash:         blockHash,
		BlockNumber:       new(big.Int).Set(blockNumber),
		TransactionIndex:  uint(statedb.TxIndex()),
	}
	receipt.Bloom = types.CreateBloom(receipt)
	return receipt, nil
}
