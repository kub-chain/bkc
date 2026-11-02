package gasprice

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/event"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
	"github.com/ethereum/go-ethereum/trie"
)

// configBackend serves only the chain config, all processBlock reads.
type configBackend struct {
	OracleBackend
	config *params.ChainConfig
}

func (b configBackend) ChainConfig() *params.ChainConfig { return b.config }

// A PoSA system tx pays no tip. When it uses more gas than the user txs, as a
// distributeReward next to one transfer does, counting it made the low reward
// percentiles zero although every user paid a 5 gwei tip.
func TestFeeHistoryRewardSkipsSystemTxs(t *testing.T) {
	config := *params.TestChainConfig
	config.Ethash = nil
	config.Clique = &params.CliqueConfig{Period: 1, Epoch: 30000}
	config.ChaophrayaBlock = big.NewInt(0)

	sealerKey, _ := crypto.GenerateKey()
	userKey, _ := crypto.GenerateKey()
	var (
		sealer       = crypto.PubkeyToAddress(sealerKey.PublicKey)
		stakeManager = common.HexToAddress("0x000000000000000000000000000000000000F001")
		signer       = types.LatestSigner(&config)
		tip          = big.NewInt(5 * params.GWei)
	)
	userTx, _ := types.SignNewTx(userKey, signer, &types.DynamicFeeTx{
		ChainID: config.ChainID, GasTipCap: tip, GasFeeCap: big.NewInt(100 * params.GWei), Gas: params.TxGas, To: &common.Address{0xbe, 0xef},
	})
	systemTx, _ := types.SignNewTx(sealerKey, signer, &types.LegacyTx{GasPrice: common.Big0, Gas: 1 << 62, To: &stakeManager})

	header := &types.Header{Number: big.NewInt(10), Coinbase: sealer, GasLimit: 30_000_000, GasUsed: 21_000 + 44_019, BaseFee: big.NewInt(30 * params.GWei)}
	receipts := types.Receipts{{GasUsed: 21_000}, {GasUsed: 44_019}}
	block := types.NewBlock(header, &types.Body{Transactions: types.Transactions{userTx, systemTx}}, receipts, trie.NewStackTrie(nil))

	oracle := &Oracle{backend: configBackend{config: &config}}
	bf := &blockFees{blockNumber: 10, header: block.Header(), block: block, receipts: receipts}
	oracle.processBlock(bf, []float64{10, 60, 90})
	for i, reward := range bf.results.reward {
		if reward.Cmp(tip) != 0 {
			t.Errorf("percentile %d: have reward %v, want the user's tip %v", i, reward, tip)
		}
	}
}

// nextFeeBackend serves a chain of headers and prices the block after one with
// the engine's KIP-1559 parameters, like the eth backend.
type nextFeeBackend struct {
	OracleBackend
	config  *params.ChainConfig
	headers []*types.Header
	feed    event.Feed
	fee     *big.Int
}

func (b *nextFeeBackend) ChainConfig() *params.ChainConfig { return b.config }

func (b *nextFeeBackend) HeaderByNumber(_ context.Context, number rpc.BlockNumber) (*types.Header, error) {
	if number == rpc.LatestBlockNumber {
		number = rpc.BlockNumber(len(b.headers) - 1)
	}
	if number < 0 || int(number) >= len(b.headers) {
		return nil, nil
	}
	return b.headers[number], nil
}

func (b *nextFeeBackend) SubscribeChainHeadEvent(ch chan<- core.ChainHeadEvent) event.Subscription {
	return b.feed.Subscribe(ch)
}

func (b *nextFeeBackend) NextBaseFee(*types.Header) *big.Int { return b.fee }

// The base fee past the newest block must come from the backend, which reads
// the parameters the producer prices that block with; the header alone lags a
// governance change of the floor by one block.
func TestFeeHistoryNextBaseFeeFromBackend(t *testing.T) {
	backend := &nextFeeBackend{config: params.TestChainConfig, fee: big.NewInt(70 * params.GWei)}
	for i := int64(0); i < 4; i++ {
		backend.headers = append(backend.headers, &types.Header{Number: big.NewInt(i), GasLimit: 30_000_000, BaseFee: big.NewInt((30 + i) * params.GWei)})
	}
	oracle := NewOracle(backend, Config{MaxHeaderHistory: 1000, MaxBlockHistory: 1000}, nil)

	_, _, baseFee, _, _, _, err := oracle.FeeHistory(context.Background(), 2, rpc.LatestBlockNumber, nil)
	if err != nil {
		t.Fatalf("FeeHistory: %v", err)
	}
	want := []*big.Int{backend.headers[2].BaseFee, backend.headers[3].BaseFee, backend.fee}
	if len(baseFee) != len(want) {
		t.Fatalf("base fees: have %v, want %v", baseFee, want)
	}
	for i := range want {
		if baseFee[i].Cmp(want[i]) != 0 {
			t.Errorf("base fee %d: have %v, want %v", i, baseFee[i], want[i])
		}
	}
}
