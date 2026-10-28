package tracers

import (
	"context"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rpc"
)

// A fork block (Lausanne, Basel, London) installs new contract code in the
// engine's Finalize: after the user txs, before the system txs. A system tx of
// that block (initialSuperNode at Basel, initKIP1559 at London) calls a method
// only the new code has. Tracing replays the block without Finalize, so it must
// apply that install itself before the first system tx; otherwise the system tx
// runs against the old code and reverts, while its receipt says it succeeded.
func TestTraceForkBlockSystemTx(t *testing.T) {
	t.Parallel()
	var (
		sys      = newAccounts(1)[0]
		contract = common.HexToAddress("0x000000000000000000000000000000000000F001")
		oldCode  = []byte{0x60, 0x00, 0x60, 0x00, 0xfd} // REVERT: the old code lacks the method
		newCode  = []byte{0x00}                         // STOP: the code the fork installs has it
		config   = &params.ChainConfig{
			ChainID: big.NewInt(1), HomesteadBlock: big.NewInt(0), EIP150Block: big.NewInt(0),
			EIP155Block: big.NewInt(0), EIP158Block: big.NewInt(0), ByzantiumBlock: big.NewInt(0),
			ConstantinopleBlock: big.NewInt(0), PetersburgBlock: big.NewInt(0), IstanbulBlock: big.NewInt(0),
			Ethash: new(params.EthashConfig),
		}
		genesis = &core.Genesis{Config: config, Alloc: types.GenesisAlloc{
			sys.addr: {Balance: big.NewInt(params.Ether)},
			contract: {Code: oldCode},
		}}
	)
	// Block 2 is the fork block: the coinbase sends a zero-price system tx to the contract.
	backend := newTestBackend(t, 2, genesis, func(i int, b *core.BlockGen) {
		if i != 1 {
			return
		}
		b.SetCoinbase(sys.addr)
		tx, _ := types.SignTx(types.NewTx(&types.LegacyTx{Nonce: 0, To: &contract, Gas: 100_000, GasPrice: big.NewInt(0)}), types.HomesteadSigner{}, sys.key)
		b.AddTx(tx)
	})
	defer backend.teardown()
	backend.systemTo = contract
	backend.prepare = func(st *state.StateDB) { st.SetCode(contract, newCode, tracing.CodeChangeUnspecified) }

	api := NewAPI(backend)
	results, err := api.TraceBlockByNumber(context.Background(), rpc.BlockNumber(2), nil)
	if err != nil {
		t.Fatalf("trace of the fork block: %v", err)
	}
	if len(results) != 1 || results[0].Error != "" {
		t.Fatalf("trace of the fork block's system tx: %+v", results)
	}
}
