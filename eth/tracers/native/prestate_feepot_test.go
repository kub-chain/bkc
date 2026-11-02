package native_test

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/tracers"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

// On BKC from Chaophraya a tx's fee goes to the fee pot (consensus.SystemAddress),
// not the coinbase. The prestate tracer in diff mode must report the pot's
// balance change, or the balance changes it shows do not add up.
func TestPrestateDiffShowsFeePot(t *testing.T) {
	config := *params.TestChainConfig
	config.ChaophrayaBlock = big.NewInt(0)
	tracer, err := tracers.DefaultDirectory.New("prestateTracer", &tracers.Context{}, json.RawMessage(`{"diffMode":true}`), &config)
	if err != nil {
		t.Fatalf("prestateTracer: %v", err)
	}
	var (
		from     = common.HexToAddress("0x1000000000000000000000000000000000000001")
		to       = common.HexToAddress("0x2000000000000000000000000000000000000002")
		coinbase = common.HexToAddress("0x3000000000000000000000000000000000000003")
		fee      = uint256.NewInt(params.TxGas * params.GWei)
		sdb, _   = state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	)
	sdb.SetBalance(from, uint256.NewInt(params.Ether), tracing.BalanceChangeUnspecified)
	tx := types.NewTransaction(0, to, common.Big1, params.TxGas, big.NewInt(params.GWei), nil)

	// What StateTransition does for a plain transfer on BKC.
	tracer.OnTxStart(&tracing.VMContext{Coinbase: coinbase, BlockNumber: big.NewInt(1), StateDB: sdb}, tx, from)
	sdb.SubBalance(from, new(uint256.Int).AddUint64(fee, 1), tracing.BalanceChangeUnspecified)
	sdb.SetNonce(from, 1, tracing.NonceChangeUnspecified)
	sdb.AddBalance(to, uint256.NewInt(1), tracing.BalanceChangeUnspecified)
	sdb.AddBalance(consensus.SystemAddress, fee, tracing.BalanceIncreaseRewardTransactionFee)
	tracer.OnTxEnd(&types.Receipt{GasUsed: params.TxGas}, nil)

	res, err := tracer.GetResult()
	if err != nil {
		t.Fatalf("GetResult: %v", err)
	}
	var diff struct {
		Post map[common.Address]struct {
			Balance *hexutil.Big `json:"balance"`
		} `json:"post"`
	}
	if err := json.Unmarshal(res, &diff); err != nil {
		t.Fatalf("result %s: %v", res, err)
	}
	pot, ok := diff.Post[consensus.SystemAddress]
	if !ok || pot.Balance == nil || pot.Balance.ToInt().Cmp(fee.ToBig()) != 0 {
		t.Fatalf("fee pot in post: have %+v (present %v), want balance %v; result %s", pot.Balance, ok, fee, res)
	}
}
