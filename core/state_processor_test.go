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

package core

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/beacon"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/consensus/misc/eip4844"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/keccak"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
)

func u64(val uint64) *uint64 { return &val }

// TestStateProcessorErrors tests the output from the 'core' errors
// as defined in core/error.go. These errors are generated when the
// blockchain imports bad blocks, meaning blocks which have valid headers but
// contain invalid transactions
func TestStateProcessorErrors(t *testing.T) {
	var (
		config  = params.MergedTestChainConfig
		signer  = types.LatestSigner(config)
		key1, _ = crypto.HexToECDSA("b71c71a67e1177ad4e901695e1b4b9ee17ae16c6668d313eac2f96dbcda3f291")
		key2, _ = crypto.HexToECDSA("0202020202020202020202020202020202020202020202020202002020202020")
	)
	var makeTx = func(key *ecdsa.PrivateKey, nonce uint64, to common.Address, amount *big.Int, gasLimit uint64, gasPrice *big.Int, data []byte) *types.Transaction {
		tx, _ := types.SignTx(types.NewTransaction(nonce, to, amount, gasLimit, gasPrice, data), signer, key)
		return tx
	}
	var mkDynamicTx = func(nonce uint64, to common.Address, gasLimit uint64, gasTipCap, gasFeeCap *big.Int) *types.Transaction {
		tx, _ := types.SignTx(types.NewTx(&types.DynamicFeeTx{
			Nonce:     nonce,
			GasTipCap: gasTipCap,
			GasFeeCap: gasFeeCap,
			Gas:       gasLimit,
			To:        &to,
			Value:     big.NewInt(0),
		}), signer, key1)
		return tx
	}
	var mkDynamicCreationTx = func(nonce uint64, gasLimit uint64, gasTipCap, gasFeeCap *big.Int, data []byte) *types.Transaction {
		tx, _ := types.SignTx(types.NewTx(&types.DynamicFeeTx{
			Nonce:     nonce,
			GasTipCap: gasTipCap,
			GasFeeCap: gasFeeCap,
			Gas:       gasLimit,
			Value:     big.NewInt(0),
			Data:      data,
		}), signer, key1)
		return tx
	}
	var mkBlobTx = func(nonce uint64, to common.Address, gasLimit uint64, gasTipCap, gasFeeCap, blobGasFeeCap *big.Int, hashes []common.Hash) *types.Transaction {
		tx, err := types.SignTx(types.NewTx(&types.BlobTx{
			Nonce:      nonce,
			GasTipCap:  uint256.MustFromBig(gasTipCap),
			GasFeeCap:  uint256.MustFromBig(gasFeeCap),
			Gas:        gasLimit,
			To:         to,
			BlobHashes: hashes,
			BlobFeeCap: uint256.MustFromBig(blobGasFeeCap),
			Value:      new(uint256.Int),
		}), signer, key1)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	var mkSetCodeTx = func(nonce uint64, to common.Address, gasLimit uint64, gasTipCap, gasFeeCap *big.Int, authlist []types.SetCodeAuthorization) *types.Transaction {
		tx, err := types.SignTx(types.NewTx(&types.SetCodeTx{
			Nonce:     nonce,
			GasTipCap: uint256.MustFromBig(gasTipCap),
			GasFeeCap: uint256.MustFromBig(gasFeeCap),
			Gas:       gasLimit,
			To:        to,
			Value:     new(uint256.Int),
			AuthList:  authlist,
		}), signer, key1)
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}

	{ // Tests against a 'recent' chain definition
		var (
			db    = rawdb.NewMemoryDatabase()
			gspec = &Genesis{
				Config: config,
				Alloc: types.GenesisAlloc{
					common.HexToAddress("0x71562b71999873DB5b286dF957af199Ec94617F7"): types.Account{
						Balance: big.NewInt(1000000000000000000), // 1 ether
						Nonce:   0,
					},
					common.HexToAddress("0xfd0810DD14796680f72adf1a371963d0745BCc64"): types.Account{
						Balance: big.NewInt(1000000000000000000), // 1 ether
						Nonce:   math.MaxUint64,
					},
				},
			}
			blockchain, _  = NewBlockChain(db, gspec, beacon.New(ethash.NewFaker()), nil)
			tooBigInitCode = [params.MaxInitCodeSize + 1]byte{}
		)

		defer blockchain.Stop()
		bigNumber := new(big.Int).SetBytes(common.MaxHash.Bytes())
		tooBigNumber := new(big.Int).Set(bigNumber)
		tooBigNumber.Add(tooBigNumber, common.Big1)
		gasLimit := blockchain.CurrentHeader().GasLimit
		for i, tt := range []struct {
			txs  []*types.Transaction
			want string
		}{
			{ // ErrNonceTooLow
				txs: []*types.Transaction{
					makeTx(key1, 0, common.Address{}, big.NewInt(0), params.TxGas, big.NewInt(875000000), nil),
					makeTx(key1, 0, common.Address{}, big.NewInt(0), params.TxGas, big.NewInt(875000000), nil),
				},
				want: "could not apply tx 1 [0x0026256b3939ed97e2c4a6f3fce8ecf83bdcfa6d507c47838c308a1fb0436f62]: nonce too low: address 0x71562b71999873DB5b286dF957af199Ec94617F7, tx: 0 state: 1",
			},
			{ // ErrNonceTooHigh
				txs: []*types.Transaction{
					makeTx(key1, 100, common.Address{}, big.NewInt(0), params.TxGas, big.NewInt(875000000), nil),
				},
				want: "could not apply tx 0 [0xdebad714ca7f363bd0d8121c4518ad48fa469ca81b0a081be3d10c17460f751b]: nonce too high: address 0x71562b71999873DB5b286dF957af199Ec94617F7, tx: 100 state: 0",
			},
			{ // ErrNonceMax
				txs: []*types.Transaction{
					makeTx(key2, math.MaxUint64, common.Address{}, big.NewInt(0), params.TxGas, big.NewInt(875000000), nil),
				},
				want: "could not apply tx 0 [0x84ea18d60eb2bb3b040e3add0eb72f757727122cc257dd858c67cb6591a85986]: nonce has max value: address 0xfd0810DD14796680f72adf1a371963d0745BCc64, nonce: 18446744073709551615",
			},
			{ // ErrGasLimitReached
				txs: []*types.Transaction{
					makeTx(key1, 0, common.Address{}, big.NewInt(0), gasLimit+1, big.NewInt(875000000), nil),
				},
				want: "could not apply tx 0 [0xd0fb3ea181e800cd55c4637c55c1f2f78137efb6bb9723e50bda3cad97208db2]: gas limit reached",
			},
			{ // ErrInsufficientFundsForTransfer
				txs: []*types.Transaction{
					makeTx(key1, 0, common.Address{}, big.NewInt(1000000000000000000), params.TxGas, big.NewInt(875000000), nil),
				},
				want: "could not apply tx 0 [0x98c796b470f7fcab40aaef5c965a602b0238e1034cce6fb73823042dd0638d74]: insufficient funds for gas * price + value: address 0x71562b71999873DB5b286dF957af199Ec94617F7 have 1000000000000000000 want 1000018375000000000",
			},
			{ // ErrInsufficientFunds
				txs: []*types.Transaction{
					makeTx(key1, 0, common.Address{}, big.NewInt(0), params.TxGas, big.NewInt(900000000000000000), nil),
				},
				want: "could not apply tx 0 [0x4a69690c4b0cd85e64d0d9ea06302455b01e10a83db964d60281739752003440]: insufficient funds for gas * price + value: address 0x71562b71999873DB5b286dF957af199Ec94617F7 have 1000000000000000000 want 18900000000000000000000",
			},
			// ErrGasUintOverflow
			// One missing 'core' error is ErrGasUintOverflow: "gas uint64 overflow",
			// In order to trigger that one, we'd have to allocate a _huge_ chunk of data, such that the
			// multiplication len(data) +gas_per_byte overflows uint64. Not testable at the moment
			{ // ErrIntrinsicGas
				txs: []*types.Transaction{
					makeTx(key1, 0, common.Address{}, big.NewInt(0), params.TxGas-1000, big.NewInt(875000000), nil),
				},
				want: "could not apply tx 0 [0xcf3b049a0b516cb4f9274b3e2a264359e2ba53b2fb64b7bda2c634d5c9d01fca]: intrinsic gas too low: have 20000, want 21000",
			},
			{ // ErrGasLimitReached
				txs: []*types.Transaction{
					makeTx(key1, 0, common.Address{}, big.NewInt(0), gasLimit+1, big.NewInt(875000000), nil),
				},
				want: "could not apply tx 0 [0xd0fb3ea181e800cd55c4637c55c1f2f78137efb6bb9723e50bda3cad97208db2]: gas limit reached",
			},
			{ // ErrFeeCapTooLow
				txs: []*types.Transaction{
					mkDynamicTx(0, common.Address{}, params.TxGas, big.NewInt(0), big.NewInt(0)),
				},
				want: "could not apply tx 0 [0xc4ab868fef0c82ae0387b742aee87907f2d0fc528fc6ea0a021459fb0fc4a4a8]: max fee per gas less than block base fee: address 0x71562b71999873DB5b286dF957af199Ec94617F7, maxFeePerGas: 0, baseFee: 875000000",
			},
			{ // ErrTipVeryHigh
				txs: []*types.Transaction{
					mkDynamicTx(0, common.Address{}, params.TxGas, tooBigNumber, big.NewInt(1)),
				},
				want: "could not apply tx 0 [0x15b8391b9981f266b32f3ab7da564bbeb3d6c21628364ea9b32a21139f89f712]: max priority fee per gas higher than 2^256-1: address 0x71562b71999873DB5b286dF957af199Ec94617F7, maxPriorityFeePerGas bit length: 257",
			},
			{ // ErrFeeCapVeryHigh
				txs: []*types.Transaction{
					mkDynamicTx(0, common.Address{}, params.TxGas, big.NewInt(1), tooBigNumber),
				},
				want: "could not apply tx 0 [0x48bc299b83fdb345c57478f239e89814bb3063eb4e4b49f3b6057a69255c16bd]: max fee per gas higher than 2^256-1: address 0x71562b71999873DB5b286dF957af199Ec94617F7, maxFeePerGas bit length: 257",
			},
			{ // ErrTipAboveFeeCap
				txs: []*types.Transaction{
					mkDynamicTx(0, common.Address{}, params.TxGas, big.NewInt(2), big.NewInt(1)),
				},
				want: "could not apply tx 0 [0xf987a31ff0c71895780a7612f965a0c8b056deb54e020bb44fa478092f14c9b4]: max priority fee per gas higher than max fee per gas: address 0x71562b71999873DB5b286dF957af199Ec94617F7, maxPriorityFeePerGas: 2, maxFeePerGas: 1",
			},
			{ // ErrInsufficientFunds
				// Available balance:           1000000000000000000
				// Effective cost:                   18375000021000
				// FeeCap * gas:                1050000000000000000
				// This test is designed to have the effective cost be covered by the balance, but
				// the extended requirement on FeeCap*gas < balance to fail
				txs: []*types.Transaction{
					mkDynamicTx(0, common.Address{}, params.TxGas, big.NewInt(1), big.NewInt(50000000000000)),
				},
				want: "could not apply tx 0 [0x413603cd096a87f41b1660d3ed3e27d62e1da78eac138961c0a1314ed43bd129]: insufficient funds for gas * price + value: address 0x71562b71999873DB5b286dF957af199Ec94617F7 have 1000000000000000000 want 1050000000000000000",
			},
			{ // Another ErrInsufficientFunds, this one to ensure that feecap/tip of max u256 is allowed
				txs: []*types.Transaction{
					mkDynamicTx(0, common.Address{}, params.TxGas, bigNumber, bigNumber),
				},
				want: "could not apply tx 0 [0xd82a0c2519acfeac9a948258c47e784acd20651d9d80f9a1c67b4137651c3a24]: insufficient funds for gas * price + value: address 0x71562b71999873DB5b286dF957af199Ec94617F7 required balance exceeds 256 bits",
			},
			{ // ErrMaxInitCodeSizeExceeded
				txs: []*types.Transaction{
					mkDynamicCreationTx(0, 520000, common.Big0, big.NewInt(params.InitialBaseFee), tooBigInitCode[:]),
				},
				want: "could not apply tx 0 [0x3a30404d42d6ccc843d7c391fd0c87b9b9795a0c174261b46d2ac95ca17b81cd]: max initcode size exceeded: code size 49153 limit 49152",
			},
			{ // ErrIntrinsicGas: Not enough gas to cover init code
				txs: []*types.Transaction{
					mkDynamicCreationTx(0, 54299, common.Big0, big.NewInt(params.InitialBaseFee), make([]byte, 320)),
				},
				want: "could not apply tx 0 [0xfd49536a9b323769d8472fcb3ebb3689b707a349379baee3e2ee3fe7baae06a1]: intrinsic gas too low: have 54299, want 54300",
			},
			{ // ErrBlobFeeCapTooLow
				txs: []*types.Transaction{
					mkBlobTx(0, common.Address{}, params.TxGas, big.NewInt(1), big.NewInt(1), big.NewInt(0), []common.Hash{(common.Hash{1})}),
				},
				want: "could not apply tx 0 [0x6c11015985ce82db691d7b2d017acda296db88b811c3c60dc71449c76256c716]: max fee per gas less than block base fee: address 0x71562b71999873DB5b286dF957af199Ec94617F7, maxFeePerGas: 1, baseFee: 875000000",
			},
			{ // ErrEmptyAuthList
				txs: []*types.Transaction{
					mkSetCodeTx(0, common.Address{}, params.TxGas, big.NewInt(params.InitialBaseFee), big.NewInt(params.InitialBaseFee), nil),
				},
				want: "could not apply tx 0 [0xc18d10f4c809dbdfa1a074c3300de9bc4b7f16a20f0ec667f6f67312b71b956a]: EIP-7702 transaction with empty auth list (sender 0x71562b71999873DB5b286dF957af199Ec94617F7)",
			},
			// ErrSetCodeTxCreate cannot be tested here: it is impossible to create a SetCode-tx with nil `to`.
			// The EstimateGas API tests test this case.
			{ // ErrGasLimitTooHigh
				txs: []*types.Transaction{
					makeTx(key1, 0, common.Address{}, big.NewInt(0), params.MaxTxGas+1, big.NewInt(875000000), nil),
				},
				want: "could not apply tx 0 [0x16505812a6da0b0150593e4d4eb90190ba64816a04b27d19ca926ebd6aff8aa0]: transaction gas limit too high (cap: 16777216, tx: 16777217)",
			},
		} {
			block := GenerateBadBlock(gspec.ToBlock(), beacon.New(ethash.NewFaker()), tt.txs, gspec.Config, false)
			_, err := blockchain.InsertChain(types.Blocks{block})
			if err == nil {
				t.Fatal("block imported without errors")
			}
			if have, want := err.Error(), tt.want; have != want {
				t.Errorf("test %d:\nhave \"%v\"\nwant \"%v\"\n", i, have, want)
			}
		}
	}

	// ErrTxTypeNotSupported, For this, we need an older chain
	{
		var (
			db    = rawdb.NewMemoryDatabase()
			gspec = &Genesis{
				Config: &params.ChainConfig{
					ChainID:             big.NewInt(1),
					HomesteadBlock:      big.NewInt(0),
					EIP150Block:         big.NewInt(0),
					EIP155Block:         big.NewInt(0),
					EIP158Block:         big.NewInt(0),
					ByzantiumBlock:      big.NewInt(0),
					ConstantinopleBlock: big.NewInt(0),
					PetersburgBlock:     big.NewInt(0),
					IstanbulBlock:       big.NewInt(0),
					ErawanBlock:         big.NewInt(0),
					ChaophrayaBlock:     nil,
					MuirGlacierBlock:    big.NewInt(0),
				},
				Alloc: types.GenesisAlloc{
					common.HexToAddress("0x71562b71999873DB5b286dF957af199Ec94617F7"): types.Account{
						Balance: big.NewInt(1000000000000000000), // 1 ether
						Nonce:   0,
					},
				},
			}
			blockchain, _ = NewBlockChain(db, gspec, ethash.NewFaker(), nil)
		)
		defer blockchain.Stop()
		for i, tt := range []struct {
			txs  []*types.Transaction
			want error
		}{
			{ // ErrTxTypeNotSupported
				txs: []*types.Transaction{
					mkDynamicTx(0, common.Address{}, params.TxGas-1000, big.NewInt(0), big.NewInt(0)),
				},
				want: types.ErrTxTypeNotSupported,
			},
		} {
			block := GenerateBadBlock(gspec.ToBlock(), ethash.NewFaker(), tt.txs, gspec.Config, true)
			_, err := blockchain.InsertChain(types.Blocks{block})
			if err == nil {
				t.Fatal("block imported without errors")
			}
			if have, want := err, tt.want; !errors.Is(have, want) {
				t.Errorf("test %d:\nhave \"%v\"\nwant \"%v\"\n", i, have, want)
			}
		}
	}

	// ErrSenderNoEOA, for this we need the sender to have contract code
	{
		var (
			db    = rawdb.NewMemoryDatabase()
			gspec = &Genesis{
				Config: config,
				Alloc: types.GenesisAlloc{
					common.HexToAddress("0x71562b71999873DB5b286dF957af199Ec94617F7"): types.Account{
						Balance: big.NewInt(1000000000000000000), // 1 ether
						Nonce:   0,
						Code:    common.FromHex("0xB0B0FACE"),
					},
				},
			}
			blockchain, _ = NewBlockChain(db, gspec, beacon.New(ethash.NewFaker()), nil)
		)
		defer blockchain.Stop()
		for i, tt := range []struct {
			txs  []*types.Transaction
			want string
		}{
			{ // ErrSenderNoEOA
				txs: []*types.Transaction{
					mkDynamicTx(0, common.Address{}, params.TxGas-1000, big.NewInt(0), big.NewInt(0)),
				},
				want: "could not apply tx 0 [0x88626ac0d53cb65308f2416103c62bb1f18b805573d4f96a3640bbbfff13c14f]: sender not an eoa: address 0x71562b71999873DB5b286dF957af199Ec94617F7, len(code): 4",
			},
		} {
			block := GenerateBadBlock(gspec.ToBlock(), beacon.New(ethash.NewFaker()), tt.txs, gspec.Config, false)
			_, err := blockchain.InsertChain(types.Blocks{block})
			if err == nil {
				t.Fatal("block imported without errors")
			}
			if have, want := err.Error(), tt.want; have != want {
				t.Errorf("test %d:\nhave \"%v\"\nwant \"%v\"\n", i, have, want)
			}
		}
	}
}

// GenerateBadBlock constructs a "block" which contains the transactions. The transactions are not expected to be
// valid, and no proper post-state can be made. But from the perspective of the blockchain, the block is sufficiently
// valid to be considered for import:
// - valid pow (fake), ancestry, difficulty, gaslimit etc
func GenerateBadBlock(parent *types.Block, engine consensus.Engine, txs types.Transactions, config *params.ChainConfig, isPOW bool) *types.Block {
	difficulty := big.NewInt(0)
	if isPOW {
		fakeChainReader := newChainMaker(nil, config, engine)
		difficulty = engine.CalcDifficulty(fakeChainReader, parent.Time()+10, &types.Header{
			Number:     parent.Number(),
			Time:       parent.Time(),
			Difficulty: parent.Difficulty(),
			UncleHash:  parent.UncleHash(),
		})
	}

	header := &types.Header{
		ParentHash: parent.Hash(),
		Coinbase:   parent.Coinbase(),
		Difficulty: difficulty,
		GasLimit:   parent.GasLimit(),
		Number:     new(big.Int).Add(parent.Number(), common.Big1),
		Time:       parent.Time() + 10,
		UncleHash:  types.EmptyUncleHash,
	}
	if config.IsLondon(header.Number) {
		header.BaseFee = eip1559.CalcBaseFee(config, parent.Header())
	}
	if config.IsShanghai(header.Number, header.Time) {
		header.WithdrawalsHash = &types.EmptyWithdrawalsHash
	}
	var receipts []*types.Receipt
	// The post-state result doesn't need to be correct (this is a bad block), but we do need something there
	// Preferably something unique. So let's use a combo of blocknum + txhash
	hasher := keccak.NewLegacyKeccak256()
	hasher.Write(header.Number.Bytes())
	var cumulativeGas uint64
	var nBlobs int
	for _, tx := range txs {
		txh := tx.Hash()
		hasher.Write(txh[:])
		receipt := types.NewReceipt(nil, false, cumulativeGas+tx.Gas())
		receipt.TxHash = tx.Hash()
		receipt.GasUsed = tx.Gas()
		receipts = append(receipts, receipt)
		cumulativeGas += tx.Gas()
		nBlobs += len(tx.BlobHashes())
	}
	header.Root = common.BytesToHash(hasher.Sum(nil))
	if config.IsCancun(header.Number, header.Time) {
		excess := eip4844.CalcExcessBlobGas(config, parent.Header(), header.Time)
		used := uint64(nBlobs * params.BlobTxBlobGasPerBlob)
		header.ExcessBlobGas = &excess
		header.BlobGasUsed = &used

		beaconRoot := common.HexToHash("0xbeac00")
		header.ParentBeaconRoot = &beaconRoot
	}
	if config.IsAmsterdam(header.Number, header.Time) {
		header.SlotNumber = new(uint64)
	}
	// Assemble and return the final block for sealing
	body := &types.Body{Transactions: txs}
	if config.IsShanghai(header.Number, header.Time) {
		body.Withdrawals = []*types.Withdrawal{}
	}
	return types.NewBlock(header, body, receipts, trie.NewStackTrie(nil))
}

// TestApplySystemTxAfterOsaka replays a PoSA system tx (coinbase -> system
// contract, gas price 0, gas 2^63-1) on an Osaka chain. ApplyMessage refuses it
// under the EIP-7825 cap; ApplySystemTx must run it and end in the same state and
// gas as the engine's own path (contract.ContractClient.applyMessage: a direct EVM
// call after the fees were moved from SystemAddress to the coinbase).
func TestApplySystemTxAfterOsaka(t *testing.T) {
	config := *params.MergedTestChainConfig
	coinbase := common.HexToAddress("0x490c7E0d747D0d5466Bf35C5655fF4A54821A336")
	target := common.HexToAddress("0xd4a1478020092e624db300714e41b3d39fc6313f")
	// runtime: SSTORE(0, CALLVALUE); LOG0(0, 0); STOP
	code := []byte{0x34, 0x60, 0x00, 0x55, 0x60, 0x00, 0x60, 0x00, 0xa0, 0x00}
	fees := uint256.NewInt(861_000_000_000_000)

	newState := func() *state.StateDB {
		sdb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		sdb.SetCode(target, code, tracing.CodeChangeUnspecified)
		sdb.SetBalance(coinbase, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
		sdb.SetNonce(coinbase, 7, tracing.NonceChangeUnspecified)
		sdb.AddBalance(consensus.SystemAddress, fees, tracing.BalanceChangeUnspecified)
		return sdb
	}
	blockCtx := vm.BlockContext{CanTransfer: CanTransfer, Transfer: Transfer, GetHash: func(uint64) common.Hash { return common.Hash{} },
		Coinbase: coinbase, BlockNumber: big.NewInt(100), Time: 1790830000, Difficulty: big.NewInt(0),
		BaseFee: big.NewInt(30 * params.GWei), GasLimit: 60_000_000, Random: &common.Hash{}}
	if !config.IsOsaka(blockCtx.BlockNumber, blockCtx.Time) {
		t.Fatal("test config must have Osaka active")
	}
	tx := types.NewTransaction(7, target, fees.ToBig(), math.MaxUint64/2, common.Big0, nil)

	// 1. The bug: ApplyMessage applies the per-tx gas cap to the system tx.
	msg := &Message{From: coinbase, To: &target, Nonce: 7, Value: fees.ToBig(), GasLimit: tx.Gas(), GasPrice: common.Big0,
		GasFeeCap: common.Big0, GasTipCap: common.Big0}
	_, err := ApplyMessage(vm.NewEVM(blockCtx, newState(), &config, vm.Config{NoBaseFee: true}), msg, NewGasPool(tx.Gas()))
	if !errors.Is(err, ErrGasLimitTooHigh) {
		t.Fatalf("ApplyMessage on a system tx: want ErrGasLimitTooHigh, got %v", err)
	}

	// 2. What the engine does on import: drain SystemAddress, Prepare, direct call, nonce+1.
	want := newState()
	want.SubBalance(consensus.SystemAddress, fees, tracing.BalanceChangeUnspecified)
	want.AddBalance(coinbase, fees, tracing.BalanceIncreaseRewardTransactionFee)
	rules := config.Rules(blockCtx.BlockNumber, false, blockCtx.Time)
	want.Prepare(rules, coinbase, coinbase, &target, vm.ActivePrecompiles(rules), nil)
	evm := vm.NewEVM(blockCtx, want, &config, vm.Config{})
	evm.SetTxContext(vm.TxContext{Origin: coinbase, GasPrice: new(uint256.Int)})
	budget := vm.NewGasBudget(tx.Gas())
	_, left, err := evm.Call(coinbase, target, nil, budget, fees)
	if err != nil {
		t.Fatal(err)
	}
	want.SetNonce(coinbase, 8, tracing.NonceChangeUnspecified)
	wantGas := left.Used(budget)

	// 3. The fix.
	got := newState()
	got.SetTxContext(tx.Hash(), 0)
	receipt, err := ApplySystemTx(vm.NewEVM(blockCtx, got, &config, vm.Config{}), got, tx, coinbase, blockCtx.BlockNumber, common.Hash{1}, blockCtx.Time)
	if err != nil {
		t.Fatalf("ApplySystemTx: %v", err)
	}
	if receipt.GasUsed != wantGas {
		t.Errorf("gasUsed: have %d, want %d (engine path)", receipt.GasUsed, wantGas)
	}
	if receipt.Status != types.ReceiptStatusSuccessful || len(receipt.Logs) != 1 {
		t.Errorf("receipt: status %d, %d logs, want success and 1 log", receipt.Status, len(receipt.Logs))
	}
	if h, w := got.IntermediateRoot(true), want.IntermediateRoot(true); h != w {
		t.Errorf("state root: have %x, want %x (engine path)", h, w)
	}
	if b := got.GetBalance(consensus.SystemAddress); !b.IsZero() {
		t.Errorf("SystemAddress balance not moved to the coinbase: %v", b)
	}
	if n := got.GetNonce(coinbase); n != 8 {
		t.Errorf("coinbase nonce: have %d, want 8", n)
	}
}

// TestApplySystemTxBlockReplay replays a block the way the tracers do: user txs
// whose fees accumulate at SystemAddress, then the system txs in Finalize order,
// a zero-value one (commitSpan / slash) before the reward distribution. Each
// system tx must use the engine's gas, and the fees must reach the coinbase only
// right before the distribution, so the earlier system tx still sees the
// coinbase balance without them.
func TestApplySystemTxBlockReplay(t *testing.T) {
	config := *params.MergedTestChainConfig
	config.ChaophrayaBlock = big.NewInt(0)
	key, _ := crypto.GenerateKey()
	user := crypto.PubkeyToAddress(key.PublicKey)
	coinbase := common.HexToAddress("0x490c7E0d747D0d5466Bf35C5655fF4A54821A336")
	userContract := common.HexToAddress("0x1000000000000000000000000000000000000001")
	spanContract := common.HexToAddress("0x2000000000000000000000000000000000000002")
	rewardContract := common.HexToAddress("0x3000000000000000000000000000000000000003")
	coinbaseBalance := uint256.NewInt(5e17)

	newState := func() *state.StateDB {
		sdb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
		// SSTORE(0, 1); STOP
		sdb.SetCode(userContract, []byte{0x60, 0x01, 0x60, 0x00, 0x55, 0x00}, tracing.CodeChangeUnspecified)
		// SSTORE(1, BALANCE(COINBASE)); SSTORE(2, 0); STOP
		sdb.SetCode(spanContract, []byte{0x41, 0x31, 0x60, 0x01, 0x55, 0x60, 0x00, 0x60, 0x02, 0x55, 0x00}, tracing.CodeChangeUnspecified)
		sdb.SetState(spanContract, common.BigToHash(big.NewInt(2)), common.BigToHash(big.NewInt(1)))
		// SSTORE(0, CALLVALUE); LOG0(0, 0); STOP
		sdb.SetCode(rewardContract, []byte{0x34, 0x60, 0x00, 0x55, 0x60, 0x00, 0x60, 0x00, 0xa0, 0x00}, tracing.CodeChangeUnspecified)
		sdb.SetBalance(user, uint256.NewInt(1e18), tracing.BalanceChangeUnspecified)
		sdb.SetBalance(coinbase, coinbaseBalance, tracing.BalanceChangeUnspecified)
		sdb.SetNonce(coinbase, 7, tracing.NonceChangeUnspecified)
		return sdb
	}
	blockCtx := vm.BlockContext{CanTransfer: CanTransfer, Transfer: Transfer, GetHash: func(uint64) common.Hash { return common.Hash{} },
		Coinbase: coinbase, BlockNumber: big.NewInt(100), Time: 1790830000, Difficulty: big.NewInt(0),
		BaseFee: big.NewInt(params.GWei), GasLimit: 60_000_000, Random: &common.Hash{}}
	signer := types.LatestSigner(&config)
	gasPrice := big.NewInt(30 * params.GWei)
	tx1, _ := types.SignTx(types.NewTransaction(0, common.Address{0xaa}, big.NewInt(1), params.TxGas, gasPrice, nil), signer, key)
	tx2, _ := types.SignTx(types.NewTransaction(1, userContract, common.Big0, 100_000, gasPrice, nil), signer, key)
	runUserTxs := func(sdb *state.StateDB) {
		for i, tx := range []*types.Transaction{tx1, tx2} {
			msg, _ := TransactionToMessage(tx, signer, blockCtx.BaseFee)
			sdb.SetTxContext(tx.Hash(), i)
			if _, err := ApplyMessage(vm.NewEVM(blockCtx, sdb, &config, vm.Config{}), msg, NewGasPool(blockCtx.GasLimit)); err != nil {
				t.Fatal(err)
			}
		}
	}
	rules := config.Rules(blockCtx.BlockNumber, false, blockCtx.Time)
	spanTx := types.NewTransaction(7, spanContract, common.Big0, math.MaxUint64/2, common.Big0, []byte{1, 2, 3, 4})

	// What the engine does on import (Clique.Finalize): commitSpan, then
	// distributeIncoming drains SystemAddress and distributes.
	want := newState()
	runUserTxs(want)
	engineCall := func(tx *types.Transaction, value *uint256.Int) uint64 {
		want.Prepare(rules, coinbase, coinbase, tx.To(), vm.ActivePrecompiles(rules), nil)
		evm := vm.NewEVM(blockCtx, want, &config, vm.Config{})
		evm.SetTxContext(vm.TxContext{Origin: coinbase, GasPrice: new(uint256.Int)})
		budget := vm.NewGasBudget(tx.Gas())
		nonce := want.GetNonce(coinbase)
		_, left, err := evm.Call(coinbase, *tx.To(), tx.Data(), budget, value)
		if err != nil {
			t.Fatal(err)
		}
		want.SetNonce(coinbase, nonce+1, tracing.NonceChangeUnspecified)
		return left.Used(budget)
	}
	wantGas := []uint64{engineCall(spanTx, new(uint256.Int))}
	fees := new(uint256.Int).Set(want.GetBalance(consensus.SystemAddress))
	if fees.IsZero() {
		t.Fatal("user txs collected no fees at SystemAddress")
	}
	want.SubBalance(consensus.SystemAddress, fees, tracing.BalanceChangeUnspecified)
	want.AddBalance(coinbase, fees, tracing.BalanceIncreaseRewardTransactionFee)
	rewardTx := types.NewTransaction(8, rewardContract, fees.ToBig(), math.MaxUint64/2, common.Big0, nil)
	wantGas = append(wantGas, engineCall(rewardTx, fees))

	// The replay.
	got := newState()
	runUserTxs(got)
	for i, tx := range []*types.Transaction{spanTx, rewardTx} {
		got.SetTxContext(tx.Hash(), 2+i)
		receipt, err := ApplySystemTx(vm.NewEVM(blockCtx, got, &config, vm.Config{}), got, tx, coinbase, blockCtx.BlockNumber, common.Hash{1}, blockCtx.Time)
		if err != nil {
			t.Fatalf("system tx %d: %v", i, err)
		}
		if receipt.GasUsed != wantGas[i] {
			t.Errorf("system tx %d gasUsed: have %d, want %d (engine path)", i, receipt.GasUsed, wantGas[i])
		}
	}
	if seen := got.GetState(spanContract, common.BigToHash(big.NewInt(1))).Big(); seen.Cmp(coinbaseBalance.ToBig()) != 0 {
		t.Errorf("coinbase balance seen by commitSpan: have %v, want %v (fees drained too early)", seen, coinbaseBalance)
	}
	if paid := got.GetState(rewardContract, common.Hash{}).Big(); paid.Cmp(fees.ToBig()) != 0 {
		t.Errorf("distributed value: have %v, want %v", paid, fees)
	}
	if h, w := got.IntermediateRoot(true), want.IntermediateRoot(true); h != w {
		t.Errorf("state root: have %x, want %x (engine path)", h, w)
	}
}

// TestApplySystemTxFinalisesLikeImport checks that the replay settles state
// after the call the way contract.applyTransaction does (Finalise(true) past
// Byzantium). The reward distribution empties SystemAddress; import deletes the
// now-empty account at that finalise, so a later transaction in the block sees
// it as non-existent. A replay that skips the finalise leaves it behind.
func TestApplySystemTxFinalisesLikeImport(t *testing.T) {
	config := *params.MergedTestChainConfig
	coinbase := common.HexToAddress("0x490c7E0d747D0d5466Bf35C5655fF4A54821A336")
	target := common.HexToAddress("0xd4a1478020092e624db300714e41b3d39fc6313f")
	fees := uint256.NewInt(861_000_000_000_000)
	sdb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	sdb.SetCode(target, []byte{0x00}, tracing.CodeChangeUnspecified) // STOP
	sdb.SetNonce(coinbase, 7, tracing.NonceChangeUnspecified)
	sdb.AddBalance(consensus.SystemAddress, fees, tracing.BalanceChangeUnspecified)
	blockCtx := vm.BlockContext{CanTransfer: CanTransfer, Transfer: Transfer, GetHash: func(uint64) common.Hash { return common.Hash{} },
		Coinbase: coinbase, BlockNumber: big.NewInt(100), Time: 1790830000, Difficulty: big.NewInt(0),
		BaseFee: big.NewInt(30 * params.GWei), GasLimit: 60_000_000, Random: &common.Hash{}}
	tx := types.NewTransaction(7, target, fees.ToBig(), math.MaxUint64/2, common.Big0, nil)
	sdb.SetTxContext(tx.Hash(), 0)
	if _, err := ApplySystemTx(vm.NewEVM(blockCtx, sdb, &config, vm.Config{}), sdb, tx, coinbase, blockCtx.BlockNumber, common.Hash{1}, blockCtx.Time); err != nil {
		t.Fatalf("ApplySystemTx: %v", err)
	}
	if sdb.Exist(consensus.SystemAddress) {
		t.Fatalf("SystemAddress still exists after the payout: the replay did not finalise the state like import does")
	}
}

// TestApplySystemTxRejectsNonCoinbase checks that the sender must be the block
// coinbase, the account the engine signs system transactions with and the one
// the fee drain funds. A wrong sender must be refused before any state moves.
func TestApplySystemTxRejectsNonCoinbase(t *testing.T) {
	config := *params.MergedTestChainConfig
	coinbase := common.HexToAddress("0x490c7E0d747D0d5466Bf35C5655fF4A54821A336")
	other := common.HexToAddress("0xabcd")
	target := common.HexToAddress("0xd4a1478020092e624db300714e41b3d39fc6313f")
	fees := uint256.NewInt(861_000_000_000_000)
	sdb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	sdb.SetCode(target, []byte{0x00}, tracing.CodeChangeUnspecified)
	sdb.AddBalance(consensus.SystemAddress, fees, tracing.BalanceChangeUnspecified)
	blockCtx := vm.BlockContext{CanTransfer: CanTransfer, Transfer: Transfer, GetHash: func(uint64) common.Hash { return common.Hash{} },
		Coinbase: coinbase, BlockNumber: big.NewInt(100), Time: 1790830000, Difficulty: big.NewInt(0),
		BaseFee: big.NewInt(30 * params.GWei), GasLimit: 60_000_000, Random: &common.Hash{}}
	tx := types.NewTransaction(0, target, fees.ToBig(), math.MaxUint64/2, common.Big0, nil)
	sdb.SetTxContext(tx.Hash(), 0)
	if _, err := ApplySystemTx(vm.NewEVM(blockCtx, sdb, &config, vm.Config{}), sdb, tx, other, blockCtx.BlockNumber, common.Hash{1}, blockCtx.Time); err == nil {
		t.Fatal("system tx from a non-coinbase sender was applied")
	}
	if bal := sdb.GetBalance(consensus.SystemAddress); bal.Cmp(fees) != 0 {
		t.Fatalf("fees moved despite the rejection: have %v, want %v", bal, fees)
	}
}

// TestApplySystemTxTracerHooks checks that tracers get the transaction
// boundaries and a receipt carrying the call's gas, which is what callTracer
// reports as the top-level gasUsed.
func TestApplySystemTxTracerHooks(t *testing.T) {
	config := *params.MergedTestChainConfig
	coinbase := common.HexToAddress("0x490c7E0d747D0d5466Bf35C5655fF4A54821A336")
	target := common.HexToAddress("0xd4a1478020092e624db300714e41b3d39fc6313f")
	sdb, _ := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	sdb.SetCode(target, []byte{0x60, 0x00, 0x60, 0x00, 0xf3}, tracing.CodeChangeUnspecified) // PUSH1 0; PUSH1 0; RETURN
	blockCtx := vm.BlockContext{CanTransfer: CanTransfer, Transfer: Transfer, GetHash: func(uint64) common.Hash { return common.Hash{} },
		Coinbase: coinbase, BlockNumber: big.NewInt(100), Time: 1790830000, Difficulty: big.NewInt(0),
		BaseFee: big.NewInt(30 * params.GWei), GasLimit: 60_000_000, Random: &common.Hash{}}
	var (
		starts int
		ended  *types.Receipt
		hooks  = &tracing.Hooks{
			OnTxStart: func(*tracing.VMContext, *types.Transaction, common.Address) { starts++ },
			OnTxEnd:   func(receipt *types.Receipt, _ error) { ended = receipt },
		}
	)
	tx := types.NewTransaction(0, target, common.Big0, math.MaxUint64/2, common.Big0, []byte{1, 2, 3})
	sdb.SetTxContext(tx.Hash(), 0)
	evm := vm.NewEVM(blockCtx, state.NewHookedState(sdb, hooks), &config, vm.Config{Tracer: hooks})
	receipt, err := ApplySystemTx(evm, sdb, tx, coinbase, blockCtx.BlockNumber, common.Hash{1}, blockCtx.Time)
	if err != nil {
		t.Fatalf("ApplySystemTx: %v", err)
	}
	if starts != 1 {
		t.Fatalf("OnTxStart calls: have %d, want 1", starts)
	}
	if ended == nil || ended.GasUsed != receipt.GasUsed || ended.TxHash != tx.Hash() || receipt.GasUsed == 0 {
		t.Fatalf("OnTxEnd receipt mismatch: have %+v, want gasUsed %d for %x", ended, receipt.GasUsed, tx.Hash())
	}
}

// systemLogEngine stands in for clique's Finalize: it appends the receipt of a
// system tx that emitted a log, as the engine does for distributeIncoming.
type systemLogEngine struct {
	consensus.Engine
	log *types.Log
}

func (e *systemLogEngine) Finalize(chain consensus.ChainHeaderReader, header *types.Header, state vm.StateDB, body *types.Body, receipts *types.Receipts, usedGas *uint64) error {
	*receipts = append(*receipts, &types.Receipt{Status: types.ReceiptStatusSuccessful, Logs: []*types.Log{e.log}})
	return nil
}

type systemLogChain struct {
	*BlockChain
	engine consensus.Engine
}

func (c *systemLogChain) Engine() consensus.Engine { return c.engine }

// The logs of the system txs Finalize appends must be in ProcessResult.Logs:
// the chain sends those to eth_subscribe("logs"), while eth_getLogs reads the
// stored receipts, so a log missing here is one only eth_getLogs returns.
func TestProcessIncludesSystemTxLogs(t *testing.T) {
	var (
		engine = ethash.NewFaker()
		gspec  = &Genesis{Config: params.TestChainConfig}
	)
	_, blocks, _ := GenerateChainWithGenesis(gspec, engine, 1, func(int, *BlockGen) {})
	chain, err := NewBlockChain(rawdb.NewMemoryDatabase(), gspec, engine, nil)
	if err != nil {
		t.Fatalf("NewBlockChain: %v", err)
	}
	defer chain.Stop()
	statedb, err := chain.StateAt(chain.Genesis().Header())
	if err != nil {
		t.Fatalf("StateAt: %v", err)
	}
	sysLog := &types.Log{Address: common.HexToAddress("0x000000000000000000000000000000000000F001")}
	processor := NewStateProcessor(&systemLogChain{BlockChain: chain, engine: &systemLogEngine{Engine: engine, log: sysLog}})
	res, err := processor.Process(context.Background(), blocks[0], statedb, vm.Config{})
	if err != nil {
		t.Fatalf("Process: %v", err)
	}
	if len(res.Receipts) != 1 {
		t.Fatalf("receipts: have %d, want the system tx's", len(res.Receipts))
	}
	if len(res.Logs) != 1 || res.Logs[0] != sysLog {
		t.Fatalf("logs: have %v, want the system tx's log", res.Logs)
	}
}
