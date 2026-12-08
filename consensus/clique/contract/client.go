package contract

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"math/big"
	"strings"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/clique/ctypes"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/internal/ethapi"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/holiman/uint256"
)

type ContractClient struct {
	stakeManagerABI        abi.ABI
	slashManagerABI        abi.ABI
	validatorSetABI        abi.ABI
	stakeManagerStorageABI abi.ABI
	bkcValidatorSet        common.Address
	config                 *params.ChainConfig
	signer                 types.Signer
	val                    common.Address
	signTxFn               ctypes.SignerTxFn
	ethAPI                 EthAPI
}

func New(config *params.ChainConfig, ethAPI EthAPI) (*ContractClient, error) {
	vABI, err := abi.JSON(strings.NewReader(validatorSetABI))
	if err != nil {
		return &ContractClient{}, err
	}
	sABI, err := abi.JSON(strings.NewReader(stakeManageABI))
	if err != nil {
		return &ContractClient{}, err
	}
	slABI, err := abi.JSON(strings.NewReader(slashABI))
	if err != nil {
		return &ContractClient{}, err
	}
	storageABI, err := abi.JSON(strings.NewReader(stakeManagerStorageABI))
	if err != nil {
		return &ContractClient{}, err
	}

	return &ContractClient{
		stakeManagerABI:        sABI,
		slashManagerABI:        slABI,
		validatorSetABI:        vABI,
		stakeManagerStorageABI: storageABI,
		ethAPI:                 ethAPI,
		config:                 config,
	}, nil
}

func (cc *ContractClient) SetSigner(signer types.Signer) {
	cc.signer = signer
}

func (cc *ContractClient) SetBKCValidatorAddress(addr common.Address) {
	cc.bkcValidatorSet = addr
}

func (cc *ContractClient) Inject(val common.Address, signTxFn ctypes.SignerTxFn) {
	cc.val = val
	cc.signTxFn = signTxFn
}

func (cc *ContractClient) GetStakeManagerVault(ctx context.Context, header *types.Header, stakeManager common.Address) (common.Address, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "stakeManagerVault"
	data, err := cc.stakeManagerABI.Pack(method)
	if err != nil {
		log.Error("Failed to pack data for stakeManagerVault", "error", err)
		return common.Address{}, err
	}

	msgData := (hexutil.Bytes)(data)
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &stakeManager,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return common.Address{}, err
	}

	var ret0 common.Address
	if err := cc.stakeManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return common.Address{}, err
	}
	return ret0, nil
}

func (cc *ContractClient) GetNftContract(ctx context.Context, header *types.Header, stakeManager common.Address) (common.Address, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "nftContract"
	data, err := cc.stakeManagerABI.Pack(method)
	if err != nil {
		log.Error("Failed to pack data for nftContract", "error", err)
		return common.Address{}, err
	}

	msgData := (hexutil.Bytes)(data)
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &stakeManager,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return common.Address{}, err
	}

	var ret0 common.Address
	if err := cc.stakeManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return common.Address{}, err
	}
	return ret0, nil
}

func (cc *ContractClient) GetKKUB(ctx context.Context, header *types.Header, stakeManager common.Address) (common.Address, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "kkub"
	data, err := cc.stakeManagerABI.Pack(method)
	if err != nil {
		log.Error("Failed to pack data for kkub", "error", err)
		return common.Address{}, err
	}

	msgData := (hexutil.Bytes)(data)
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &stakeManager,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return common.Address{}, err
	}

	var ret0 common.Address
	if err := cc.stakeManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return common.Address{}, err
	}
	return ret0, nil
}

func (cc *ContractClient) GetStakeManagerStorage(ctx context.Context, header *types.Header) (common.Address, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "stakeManagerStorage"
	data, err := cc.validatorSetABI.Pack(method)
	if err != nil {
		log.Error("Unable to pack tx for stakeManagerStorage", "error", err)
		return common.Address{}, err
	}

	msgData := (hexutil.Bytes)(data)
	toAddress := cc.bkcValidatorSet
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &toAddress,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return common.Address{}, err
	}

	var ret0 common.Address
	if err := cc.validatorSetABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return common.Address{}, err
	}
	return ret0, nil
}

func (cc *ContractClient) Slash(contract common.Address, spoiledVal common.Address, chain consensus.ChainHeaderReader, state *state.StateDB, header *types.Header, cx ctypes.ChainContext,
	txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool, currentSpan *big.Int) error {
	method := "slash"
	data, err := cc.slashManagerABI.Pack(method,
		spoiledVal,
		currentSpan,
	)
	if err != nil {
		log.Error("Unable to pack tx for slash", "error", err)
		return err
	}
	msg := getSystemMessage(header.Coinbase, contract, data, common.Big0)
	return cc.applyTransaction(msg, state, header, cx, txs, receipts, receivedTxs, usedGas, mining)
}

func (cc *ContractClient) GetCurrentSpan(ctx context.Context, header *types.Header) (*big.Int, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "currentSpanNumber"
	data, err := cc.validatorSetABI.Pack(method)
	if err != nil {
		log.Error("Unable to pack tx for currentSpanNumber", "error", err)
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	toAddress := cc.bkcValidatorSet
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &toAddress,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 *big.Int
	if err := cc.validatorSetABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return nil, err
	}
	return ret0, nil
}

func (cc *ContractClient) DistributeToValidator(contract common.Address, amount *big.Int, validator common.Address,
	state *state.StateDB, header *types.Header, chain ctypes.ChainContext,
	txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool) error {
	method := "distributeReward"
	data, err := cc.stakeManagerABI.Pack(method)
	if err != nil {
		log.Error("Unable to pack tx for distributeReward", "error", err)
		return err
	}
	msg := getSystemMessage(header.Coinbase, contract, data, amount)
	return cc.applyTransaction(msg, state, header, chain, txs, receipts, receivedTxs, usedGas, mining)
}

func (cc *ContractClient) InitialSuperNode(contract common.Address, validatorId uint64, superNodeAddress common.Address, state *state.StateDB, header *types.Header, chain ctypes.ChainContext,
	txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool) error {
	method := "initialSuperNode"
	data, err := cc.stakeManagerABI.Pack(method,
		big.NewInt(int64(validatorId)),
		superNodeAddress,
	)
	if err != nil {
		log.Error("Unable to pack tx for initialSuperNode", "error", err)
		return err
	}
	msg := getSystemMessage(header.Coinbase, contract, data, common.Big0)
	return cc.applyTransaction(msg, state, header, chain, txs, receipts, receivedTxs, usedGas, mining)
}

func (cc *ContractClient) CommitSpan(val common.Address, state *state.StateDB, header *types.Header, chain ctypes.ChainContext,
	txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool, validatorBytes []byte) error {
	method := "commitSpan"
	data, err := cc.validatorSetABI.Pack(method,
		validatorBytes,
	)
	if err != nil {
		log.Error("Unable to pack tx for commitSpan", "error", err)
		return err
	}
	validatorContract := cc.bkcValidatorSet
	msg := getSystemMessage(header.Coinbase, validatorContract, data, common.Big0)
	return cc.applyTransaction(msg, state, header, chain, txs, receipts, receivedTxs, usedGas, mining)
}

func (cc *ContractClient) IsSlashed(contract common.Address, chain consensus.ChainHeaderReader, signer common.Address, span *big.Int, header *types.Header) (bool, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "isSignerSlashed"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	data, err := cc.slashManagerABI.Pack(
		method,
		signer,
		span,
	)
	if err != nil {
		log.Error("Unable to pack tx for isSignerSlashed", "error", err)
		return false, err
	}

	msgData := (hexutil.Bytes)(data)
	toAddress := contract
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &toAddress,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return false, err
	}
	var out bool
	if err := cc.slashManagerABI.UnpackIntoInterface(&out, method, result); err != nil {
		return false, err
	}
	return out, nil
}

func (cc *ContractClient) GetCurrentValidators(headerHash common.Hash, blockNumber *big.Int) ([]*ctypes.Validator, *ctypes.SystemContracts, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(headerHash, false)
	method := "getValidators"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	data, err := cc.validatorSetABI.Pack(
		method,
		blockNumber,
	)
	if err != nil {
		log.Error("Unable to pack tx for getValidators", "error", err)
		return nil, nil, err
	}

	msgData := (hexutil.Bytes)(data)
	toAddress := cc.bkcValidatorSet
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &toAddress,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, nil, err
	}

	var (
		ret0 = new([]common.Address)
		ret1 = new([]*big.Int)
		ret2 = new([3]common.Address)
	)
	out := &[]interface{}{
		ret0,
		ret1,
		ret2,
	}

	if err := cc.validatorSetABI.UnpackIntoInterface(out, method, result); err != nil {
		return nil, nil, err
	}

	valz := make([]*ctypes.Validator, len(*ret0))
	for i, a := range *ret0 {
		valz[i] = &ctypes.Validator{
			Address:     a,
			VotingPower: (*ret1)[i].Uint64(),
		}
	}
	ca := &ctypes.SystemContracts{
		StakeManager: (*ret2)[0],
		SlashManager: (*ret2)[1],
		OfficialNode: (*ret2)[2],
	}
	return valz, ca, nil
}

func (cc *ContractClient) GetCurrentValidatorsWithSuperNode(headerHash common.Hash, blockNumber *big.Int) ([]*ctypes.Validator, *ctypes.SystemContracts, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(headerHash, false)
	method := "getValidators"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	data, err := cc.validatorSetABI.Pack(
		method,
		blockNumber,
	)
	if err != nil {
		log.Error("Unable to pack tx for getValidators", "error", err)
		return nil, nil, err
	}

	msgData := (hexutil.Bytes)(data)
	toAddress := cc.bkcValidatorSet
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &toAddress,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, nil, err
	}

	var (
		ret0 = new([]common.Address)
		ret1 = new([]*big.Int)
		ret2 = new([3]common.Address)
	)
	out := &[]interface{}{
		ret0,
		ret1,
		ret2,
	}

	if err := cc.validatorSetABI.UnpackIntoInterface(out, method, result); err != nil {
		return nil, nil, err
	}

	valz := make([]*ctypes.Validator, len(*ret0))
	for i, a := range *ret0 {
		valz[i] = &ctypes.Validator{
			Address:     a,
			VotingPower: (*ret1)[i].Uint64(),
		}
	}

	// From Zurich the super node is the one getValidators returns. The
	// contract switches it two blocks before the valid block of a change,
	// which is the state the header closing the span is built on, so the
	// snapshot adopts the new super node in the span SlashManager starts to
	// accept it. superNode() below returns the new one right after the
	// change: with a valid block two spans ahead that left one span in which
	// neither super node could seal a backup block.
	if cc.config.IsZurich(new(big.Int).Sub(blockNumber, common.Big1)) {
		return valz, &ctypes.SystemContracts{
			StakeManager: (*ret2)[0],
			SlashManager: (*ret2)[1],
			SuperNode:    (*ret2)[2],
		}, nil
	}

	method = "stakeManagerStorage"
	data, err = cc.validatorSetABI.Pack(method)
	if err != nil {
		log.Error("Unable to pack tx for stakeManagerStorage", "error", err)
		return nil, nil, err
	}

	msgData = (hexutil.Bytes)(data)
	toAddress = cc.bkcValidatorSet
	gas = (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err = cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &toAddress,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, nil, err
	}

	var stakeManagerStorageAddr common.Address
	if err := cc.validatorSetABI.UnpackIntoInterface(&stakeManagerStorageAddr, method, result); err != nil {
		return nil, nil, err
	}

	method = "superNode"
	data, err = cc.stakeManagerStorageABI.Pack(method)
	if err != nil {
		log.Error("Unable to pack tx for superNode", "error", err)
		return nil, nil, err
	}

	msgData = (hexutil.Bytes)(data)
	gas = (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err = cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &stakeManagerStorageAddr,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, nil, err
	}

	var superNode common.Address
	if err := cc.stakeManagerStorageABI.UnpackIntoInterface(&superNode, method, result); err != nil {
		return nil, nil, err
	}

	ca := &ctypes.SystemContracts{
		StakeManager: (*ret2)[0],
		SlashManager: (*ret2)[1],
		SuperNode:    superNode,
	}
	return valz, ca, nil
}

func (cc *ContractClient) GetEligibleValidators(headerHash common.Hash, blockNumber uint64) ([]*ctypes.Validator, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(headerHash, false)
	method := "getEligibleValidators"

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	data, err := cc.validatorSetABI.Pack(method)
	if err != nil {
		log.Error("Unable to pack tx for getEligibleValidators", "error", err)
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	toAddress := cc.bkcValidatorSet
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &toAddress,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 = new([]struct {
		Address     common.Address
		VotingPower *big.Int
	})

	if err := cc.validatorSetABI.UnpackIntoInterface(ret0, method, result); err != nil {
		return nil, err
	}
	valz := make([]*ctypes.Validator, len(*ret0))
	for i, a := range *ret0 {
		valz[i] = &ctypes.Validator{
			Address:     a.Address,
			VotingPower: new(big.Int).Div(a.VotingPower, new(big.Int).SetInt64(int64(math.Pow(10, 18)))).Uint64(),
		}
	}

	return valz, nil
}

func (cc *ContractClient) GetSlashThreshold(ctx context.Context, header *types.Header, slashManager common.Address) (*big.Int, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "threshold"
	data, err := cc.slashManagerABI.Pack(method)
	if err != nil {
		log.Error("Unable to pack tx for GetSlashThreshold", "error", err)
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	toAddress := slashManager
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &toAddress,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 *big.Int
	if err := cc.slashManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return nil, err
	}
	return ret0, nil
}

func (cc *ContractClient) GetSlashEpochSize(ctx context.Context, header *types.Header, slashManager common.Address) (*big.Int, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "maxEpochSize"
	data, err := cc.slashManagerABI.Pack(method)
	if err != nil {
		log.Error("Unable to pack tx for GetSlashEpochSize", "error", err)
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	toAddress := slashManager
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &toAddress,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 *big.Int
	if err := cc.slashManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return nil, err
	}
	return ret0, nil
}

func (cc *ContractClient) GetSoloSlashRate(ctx context.Context, header *types.Header, stakeManagerStorage common.Address) (*big.Int, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "soloSlashRate"
	data, err := cc.stakeManagerStorageABI.Pack(method)
	if err != nil {
		log.Error("Unable to pack tx for GetSoloSlashRate", "error", err)
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	toAddress := stakeManagerStorage
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &toAddress,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 *big.Int
	if err := cc.stakeManagerStorageABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return nil, err
	}
	return ret0, nil
}

func (cc *ContractClient) GetValidatorInfoValidatorShareContractByIndex(ctx context.Context, header *types.Header, stakeManagerStorage common.Address, index *big.Int) (common.Address, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "getValidatorInfoValidatorShareContractByIndex"
	data, err := cc.stakeManagerStorageABI.Pack(
		method,
		index,
	)
	if err != nil {
		log.Error("Unable to pack tx for GetValidatorInfoValidatorShareContractByIndex", "error", err)
		return common.Address{}, err
	}

	msgData := (hexutil.Bytes)(data)
	toAddress := stakeManagerStorage
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &toAddress,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return common.Address{}, err
	}

	var ret0 common.Address
	if err := cc.stakeManagerStorageABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return common.Address{}, err
	}
	return ret0, nil
}

// getSystemMessage constructs a system message for state mutation calls.
func getSystemMessage(from, toAddress common.Address, data []byte, value *big.Int) callmsg {
	return callmsg{
		ethereum.CallMsg{
			From:     from,
			Gas:      math.MaxUint64 / 2,
			GasPrice: big.NewInt(0),
			Value:    value,
			To:       &toAddress,
			Data:     data,
		},
	}
}

func (cc *ContractClient) applyTransaction(
	msg callmsg,
	state *state.StateDB,
	header *types.Header,
	chainContext ctypes.ChainContext,
	txs *[]*types.Transaction, receipts *[]*types.Receipt,
	receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool,
) (err error) {
	nonce := state.GetNonce(msg.From())
	expectedTx := types.NewTransaction(nonce, *msg.To(), msg.Value(), msg.Gas(), msg.GasPrice(), msg.Data())
	expectedHash := cc.signer.Hash(expectedTx)
	if msg.From() == cc.val && mining && cc.signTxFn != nil {
		expectedTx, err = cc.signTxFn(accounts.Account{Address: msg.From()}, expectedTx, cc.config.ChainID)
		if err != nil {
			return err
		}
	} else {
		if receivedTxs == nil || len(*receivedTxs) == 0 || (*receivedTxs)[0] == nil {
			return errors.New("supposed to get a actual transaction, but get none")
		}
		actualTx := (*receivedTxs)[0]
		if !bytes.Equal(cc.signer.Hash(actualTx).Bytes(), expectedHash.Bytes()) {
			return fmt.Errorf("expected tx hash %v, get %v, nonce %d, to %s, value %s, gas %d, gasPrice %s, data %s", expectedHash.String(), actualTx.Hash().String(),
				expectedTx.Nonce(),
				expectedTx.To().String(),
				expectedTx.Value().String(),
				expectedTx.Gas(),
				expectedTx.GasPrice().String(),
				hex.EncodeToString(expectedTx.Data()),
			)
		}
		expectedTx = actualTx
		*receivedTxs = (*receivedTxs)[1:]
	}
	state.SetTxContext(expectedTx.Hash(), len(*txs))
	// Reset the EIP-2929 access list (and EIP-1153 transient storage) the way a
	// regular transaction does in core.StateTransition. Without this, addresses
	// warmed by earlier txs in the block stay warm, so the system tx is charged
	// less gas when sealing than when the same tx is replayed or traced. The
	// coinbase is resolved the same way applyMessage's EVM resolves it (the
	// recovered signer pre-Erawan, header.Coinbase after), so the warmed address
	// matches the one the EVM sees.
	coinbase := core.NewEVMBlockContext(header, chainContext, nil).Coinbase
	rules := cc.config.Rules(header.Number, false, header.Time)
	state.Prepare(rules, msg.From(), coinbase, msg.To(), vm.ActivePrecompiles(rules), nil)
	gasUsed, err := applyMessage(msg, state, header, cc.config, chainContext)
	if err != nil {
		return err
	}
	*txs = append(*txs, expectedTx)
	var root []byte
	if cc.config.IsByzantium(header.Number) {
		state.Finalise(true)
	} else {
		root = state.IntermediateRoot(cc.config.IsEIP158(header.Number)).Bytes()
	}
	*usedGas += gasUsed
	receipt := types.NewReceipt(root, false, *usedGas)
	receipt.TxHash = expectedTx.Hash()
	receipt.GasUsed = gasUsed
	receipt.Logs = state.GetLogs(expectedTx.Hash(), header.Number.Uint64(), header.Hash(), header.Time)
	receipt.Bloom = types.CreateBloom(receipt)
	receipt.BlockHash = header.Hash()
	receipt.BlockNumber = header.Number
	receipt.TransactionIndex = uint(state.TxIndex())
	*receipts = append(*receipts, receipt)
	state.SetNonce(msg.From(), nonce+1, tracing.NonceChangeUnspecified)
	return nil
}

func applyMessage(
	msg callmsg,
	state *state.StateDB,
	header *types.Header,
	chainConfig *params.ChainConfig,
	chainContext ctypes.ChainContext,
) (uint64, error) {
	blockCtx := core.NewEVMBlockContext(header, chainContext, nil)
	vmenv := vm.NewEVM(blockCtx, state, chainConfig, vm.Config{})
	vmenv.SetTxContext(vm.TxContext{
		Origin:   msg.From(),
		GasPrice: new(uint256.Int),
	})
	initialGas := vm.NewGasBudget(msg.Gas())
	val, overflow := uint256.FromBig(msg.Value())
	if overflow {
		return 0, fmt.Errorf("value overflow converting %s to uint256", msg.Value())
	}
	ret, leftOverGas, err := vmenv.Call(msg.From(), *msg.To(), msg.Data(), initialGas, val)
	if err != nil {
		log.Error("apply message failed", "msg", hex.EncodeToString(ret), "err", err)
	}
	return leftOverGas.Used(initialGas), err
}

// callmsg implements ethereum.CallMsg as a value type.
type callmsg struct {
	ethereum.CallMsg
}

func (m callmsg) From() common.Address { return m.CallMsg.From }
func (m callmsg) Nonce() uint64        { return 0 }
func (m callmsg) CheckNonce() bool     { return false }
func (m callmsg) To() *common.Address  { return m.CallMsg.To }
func (m callmsg) GasPrice() *big.Int   { return m.CallMsg.GasPrice }
func (m callmsg) Gas() uint64          { return m.CallMsg.Gas }
func (m callmsg) Value() *big.Int      { return m.CallMsg.Value }
func (m callmsg) Data() []byte         { return m.CallMsg.Data }

func (cc *ContractClient) GetElasticityMultiplier(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "elasticityMultiplier"
	data, err := cc.stakeManagerABI.Pack(method)
	if err != nil {
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &stakeManager,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 *big.Int
	if err := cc.stakeManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return nil, err
	}
	return ret0, nil
}

func (cc *ContractClient) GetActiveElasticityMultiplier(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "getActiveElasticityMultiplier"
	data, err := cc.stakeManagerABI.Pack(method)
	if err != nil {
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &stakeManager,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 *big.Int
	if err := cc.stakeManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return nil, err
	}
	return ret0, nil
}

func (cc *ContractClient) GetActiveBaseFee(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "getActiveBaseFee"
	data, err := cc.stakeManagerABI.Pack(method)
	if err != nil {
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &stakeManager,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 *big.Int
	if err := cc.stakeManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return nil, err
	}
	return ret0, nil
}

func (cc *ContractClient) GetBaseFeeChangeDenominator(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "baseFeeChangeDenominator"
	data, err := cc.stakeManagerABI.Pack(method)
	if err != nil {
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &stakeManager,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 *big.Int
	if err := cc.stakeManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return nil, err
	}
	return ret0, nil
}

func (cc *ContractClient) GetActiveBaseFeeChangeDenominator(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "getActiveBaseFeeChangeDenominator"
	data, err := cc.stakeManagerABI.Pack(method)
	if err != nil {
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &stakeManager,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 *big.Int
	if err := cc.stakeManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return nil, err
	}
	return ret0, nil
}

func (cc *ContractClient) GetBurnRatio(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "burnRatio"
	data, err := cc.stakeManagerABI.Pack(method)
	if err != nil {
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &stakeManager,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 uint16
	if err := cc.stakeManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return nil, err
	}
	return big.NewInt(int64(ret0)), nil
}

func (cc *ContractClient) GetActiveBurnRatio(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "getActiveBurnRatio"
	data, err := cc.stakeManagerABI.Pack(method)
	if err != nil {
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &stakeManager,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 uint16
	if err := cc.stakeManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return nil, err
	}
	return big.NewInt(int64(ret0)), nil
}

func (cc *ContractClient) GetBurnCap(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "burnCap"
	data, err := cc.stakeManagerABI.Pack(method)
	if err != nil {
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &stakeManager,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 *big.Int
	if err := cc.stakeManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return nil, err
	}
	return ret0, nil
}

func (cc *ContractClient) GetTotalBurned(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error) {
	blockNr := rpc.BlockNumberOrHashWithHash(header.ParentHash, false)
	method := "totalBurned"
	data, err := cc.stakeManagerABI.Pack(method)
	if err != nil {
		return nil, err
	}

	msgData := (hexutil.Bytes)(data)
	gas := (hexutil.Uint64)(uint64(math.MaxUint64 / 2))
	result, err := cc.ethAPI.Call(ctx, ethapi.TransactionArgs{
		Gas:  &gas,
		To:   &stakeManager,
		Data: &msgData,
	}, &blockNr, nil, nil)
	if err != nil {
		return nil, err
	}

	var ret0 *big.Int
	if err := cc.stakeManagerABI.UnpackIntoInterface(&ret0, method, result); err != nil {
		return nil, err
	}
	return ret0, nil
}

// InitKIP1559Params seeds the KIP-1559 parameters at the London fork.
//
// The call goes to StakeManager, not to StakeManagerStorage where the values
// actually live. The storage setters are onlyStakeManager and a contract has no
// key to sign a transaction with, so the client cannot reach them directly;
// StakeManager exposes initKIP1559 under onlyCoinbase and forwards.
//
// Shaped after InitialSuperNode, the Basel equivalent: a system transaction
// signed by the block producer. Sending it as a transaction rather than a bare
// EVM message is what leaves a receipt and a KIP1559Initialized log for indexers
// to follow, since the fork is applied by the client and never appears as a user
// transaction.
//
// Every value is active from the fork block itself.
func (cc *ContractClient) InitKIP1559Params(
	stakeManager common.Address,
	state *state.StateDB,
	header *types.Header,
	chain ctypes.ChainContext,
	txs *[]*types.Transaction, receipts *[]*types.Receipt,
	receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool,
) error {
	method := "initKIP1559"
	activeFrom := new(big.Int).Set(header.Number)
	data, err := cc.stakeManagerABI.Pack(method,
		big.NewInt(params.ElasticityMultiplier),
		big.NewInt(params.InitialBaseFee),
		big.NewInt(params.BaseFeeChangeDenominator),
		uint16(params.BurnRatio),
		big.NewInt(params.BurnCap),
		activeFrom,
	)
	if err != nil {
		log.Error("Unable to pack tx for initKIP1559", "error", err)
		return err
	}
	msg := getSystemMessage(header.Coinbase, stakeManager, data, common.Big0)
	if err := cc.applyTransaction(msg, state, header, chain, txs, receipts, receivedTxs, usedGas, mining); err != nil {
		return err
	}
	log.Info("Seeded KIP-1559 parameters", "number", header.Number, "stakeManager", stakeManager)
	return nil
}
