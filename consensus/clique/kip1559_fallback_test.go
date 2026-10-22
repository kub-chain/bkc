// Copyright 2024 The go-ethereum Authors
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
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// The headers below are a real pair from a devnet running with an on-chain
// elasticity of 4. That devnet predates the per-mille elasticity and stored a
// plain 4; the same elasticity is 4000 today. Block 33,580,536 filled 217,348,812 of a 223,697,019 gas
// limit, and 33,580,537 carried a base fee of 30,865,945,702 and a gas limit
// 218,453 lower -- exactly the parent/1024 step, so the header is at the edge
// of what VerifyGaslimit allows.
const (
	fallbackParentNumber   = 33580536
	fallbackParentGasLimit = 223697019
	fallbackParentGasUsed  = 217348812
	fallbackChildGasLimit  = 223478566
	fallbackObservedFee    = 30865945702 // what the chain actually carried on 33,580,537
	fallbackLondonBlock    = 33577456
)

func fallbackParent() *types.Header {
	return &types.Header{
		Number:   big.NewInt(fallbackParentNumber),
		GasLimit: fallbackParentGasLimit,
		GasUsed:  fallbackParentGasUsed,
		BaseFee:  big.NewInt(params.InitialBaseFee),
	}
}

// onChainConfig is what a node that could read StakeManager ends up holding.
func onChainConfig(elasticity uint64) *params.ChainConfig {
	return &params.ChainConfig{
		LondonBlock:              big.NewInt(fallbackLondonBlock),
		ElasticityMultiplier:     elasticity,
		BaseFee:                  big.NewInt(params.InitialBaseFee),
		BaseFeeChangeDenominator: params.BaseFeeChangeDenominator,
	}
}

// fallbackConfig is what a node that could not read it is left holding: the
// EIP-1559 fields stay zero, so CalcBaseFee substitutes the package defaults.
func fallbackConfig() *params.ChainConfig {
	return &params.ChainConfig{LondonBlock: big.NewInt(fallbackLondonBlock)}
}

// TestKIP1559FallbackDiverges pins down what happens when a node cannot read the
// KIP-1559 parameters off StakeManager.
//
// verifyCascadingFields reads all three parameters with an eth_call and keeps
// whatever DefaultEIP1559Config left in place whenever a read returns an error
// (consensus/clique/clique.go, the `err == nil &&` guards). The read failing is
// not a chain-wide event -- it fails on one node, for reasons local to that
// node: its RPC is busy, or the parent state it reads at has been pruned. So
// one node can price a block with the on-chain elasticity while its neighbour
// prices the same block with the default, and the two disagree about the
// header. That is a chain split, not a degraded RPC.
func TestKIP1559FallbackDiverges(t *testing.T) {
	parent := fallbackParent()

	onChain := onChainConfig(4000)
	if got := eip1559.CalcBaseFee(onChain, parent); got.Uint64() != fallbackObservedFee {
		t.Fatalf("on-chain parameters do not reproduce the chain: got %d, chain carried %d", got, fallbackObservedFee)
	}

	fell := eip1559.CalcBaseFee(fallbackConfig(), parent)
	if fell.Uint64() == fallbackObservedFee {
		t.Fatalf("fallback agreed with the on-chain parameters (%d); this test no longer proves anything", fell)
	}
	t.Logf("on-chain elasticity 4000 -> baseFee %d (matches the chain)", fallbackObservedFee)
	t.Logf("fallback elasticity %d -> baseFee %d", params.ElasticityMultiplier, fell)

	// The divergence is not confined to the base fee: the header the chain
	// actually produced is accepted under the on-chain parameters and rejected
	// under the fallback, which is what the split looks like from the outside.
	header := &types.Header{
		Number:   new(big.Int).Add(parent.Number, big.NewInt(1)),
		GasLimit: fallbackChildGasLimit,
		GasUsed:  fallbackParentGasUsed,
		BaseFee:  big.NewInt(fallbackObservedFee),
	}
	if err := eip1559.VerifyEIP1559Header(onChain, parent, header); err != nil {
		t.Fatalf("the chain's own header failed verification under on-chain parameters: %v", err)
	}
	err := eip1559.VerifyEIP1559Header(fallbackConfig(), parent, header)
	if err == nil {
		t.Fatal("fallback accepted a header it priced differently; expected it to reject")
	}
	t.Logf("fallback rejects the chain's header: %v", err)
}

// TestKIP1559ElasticityDisagreementSplits shows that any disagreement about the
// elasticity alone is enough, not just the all-or-nothing fallback.
//
// The three reads in verifyCascadingFields are guarded separately, so they can
// fail separately. On this chain the default base fee and denominator happen to
// equal the seeded on-chain values, which leaves the elasticity as the one
// parameter a partial failure can actually change -- and one value apart is
// already a different header.
func TestKIP1559ElasticityDisagreementSplits(t *testing.T) {
	parent := fallbackParent()

	seen := make(map[uint64][]uint64)
	for _, elasticity := range []uint64{1000, 2000, 4000, 8000} {
		fee := eip1559.CalcBaseFee(onChainConfig(elasticity), parent).Uint64()
		seen[fee] = append(seen[fee], elasticity)
		t.Logf("elasticity %d -> target %d, baseFee %d",
			elasticity, eip1559.GasTarget(parent.GasLimit, elasticity), fee)
	}
	for fee, elasticities := range seen {
		if len(elasticities) > 1 {
			t.Errorf("elasticities %v all price the block at %d; the test's premise is that they differ", elasticities, fee)
		}
	}
	if len(seen) != 4 {
		t.Errorf("expected 4 distinct base fees, got %d", len(seen))
	}
}
