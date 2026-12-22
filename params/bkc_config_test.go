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

package params

import (
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
)

// bkcTestConfig is a pre-merge chain with every BKC hardfork scheduled.
func bkcTestConfig() *ChainConfig {
	return &ChainConfig{
		ChainID:                big.NewInt(25925),
		HomesteadBlock:         big.NewInt(0),
		EIP150Block:            big.NewInt(0),
		EIP155Block:            big.NewInt(0),
		EIP158Block:            big.NewInt(0),
		ByzantiumBlock:         big.NewInt(0),
		ConstantinopleBlock:    big.NewInt(0),
		PetersburgBlock:        big.NewInt(0),
		IstanbulBlock:          big.NewInt(0),
		ErawanBlock:            big.NewInt(100),
		ChaophrayaBlock:        big.NewInt(200),
		ChaophrayaBangkokBlock: big.NewInt(250),
		LausanneBlock:          big.NewInt(300),
		BaselBlock:             &BaselConfig{Block: big.NewInt(400), Period: 3, SuperNode: common.Address{1}, SuperNodeOwner: common.Address{2}},
		ZurichBlock:            &ZurichConfig{Block: big.NewInt(500), Period: 1},
		Clique:                 &CliqueConfig{Period: 5, Epoch: 30000},
	}
}

// TestBKCForkOrder checks that ChaophrayaBangkok must sit between Chaophraya and
// Lausanne.
func TestBKCForkOrder(t *testing.T) {
	if err := bkcTestConfig().CheckConfigForkOrder(); err != nil {
		t.Fatalf("ordered config rejected: %v", err)
	}
	early := bkcTestConfig()
	early.ChaophrayaBangkokBlock = big.NewInt(150)
	if err := early.CheckConfigForkOrder(); err == nil {
		t.Fatal("ChaophrayaBangkok before Chaophraya accepted")
	}
	late := bkcTestConfig()
	late.ChaophrayaBangkokBlock = big.NewInt(350)
	if err := late.CheckConfigForkOrder(); err == nil {
		t.Fatal("ChaophrayaBangkok after Lausanne accepted")
	}
	unset := bkcTestConfig()
	unset.ChaophrayaBangkokBlock = nil // mainnet: optional
	if err := unset.CheckConfigForkOrder(); err != nil {
		t.Fatalf("config without ChaophrayaBangkok rejected: %v", err)
	}
}

// TestBKCForkParamsCompatible checks that changing Basel or Zurich parameters,
// or the Clique span, once the fork that uses them is active needs a rewind to
// before that fork, and that changing them before activation does not.
func TestBKCForkParamsCompatible(t *testing.T) {
	for _, tt := range []struct {
		name   string
		change func(*ChainConfig)
		head   uint64
		rewind uint64 // 0: compatible
	}{
		{"same config", func(*ChainConfig) {}, 600, 0},
		{"Basel period before Basel", func(c *ChainConfig) { c.BaselBlock.Period = 2 }, 399, 0},
		{"Basel period after Basel", func(c *ChainConfig) { c.BaselBlock.Period = 2 }, 400, 399},
		{"Basel super node after Basel", func(c *ChainConfig) { c.BaselBlock.SuperNode = common.Address{9} }, 450, 399},
		{"Basel super node owner after Basel", func(c *ChainConfig) { c.BaselBlock.SuperNodeOwner = common.Address{9} }, 450, 399},
		{"Zurich period before Zurich", func(c *ChainConfig) { c.ZurichBlock.Period = 2 }, 499, 0},
		{"Zurich period after Zurich", func(c *ChainConfig) { c.ZurichBlock.Period = 2 }, 500, 499},
		{"Clique span before Chaophraya", func(c *ChainConfig) { c.Clique.Span = 100 }, 199, 0},
		{"Clique span after Chaophraya", func(c *ChainConfig) { c.Clique.Span = 100 }, 200, 199},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stored, incoming := bkcTestConfig(), bkcTestConfig()
			tt.change(incoming)
			err := stored.CheckCompatible(incoming, tt.head, 0)
			switch {
			case tt.rewind == 0 && err != nil:
				t.Fatalf("unexpected incompatibility: %v", err)
			case tt.rewind != 0 && err == nil:
				t.Fatal("parameter change accepted")
			case tt.rewind != 0 && err.RewindToBlock != tt.rewind:
				t.Fatalf("rewind to %d, want %d (%v)", err.RewindToBlock, tt.rewind, err)
			}
		})
	}
}
