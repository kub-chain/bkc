// Copyright 2017 The go-ethereum Authors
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
	"encoding/json"
	"math"
	"math/big"
	"reflect"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCheckCompatible(t *testing.T) {
	type test struct {
		stored, new   *ChainConfig
		headBlock     uint64
		headTimestamp uint64
		wantErr       *ConfigCompatError
	}
	tests := []test{
		{stored: AllEthashProtocolChanges, new: AllEthashProtocolChanges, headBlock: 0, headTimestamp: 0, wantErr: nil},
		{stored: AllEthashProtocolChanges, new: AllEthashProtocolChanges, headBlock: 0, headTimestamp: uint64(time.Now().Unix()), wantErr: nil},
		{stored: AllEthashProtocolChanges, new: AllEthashProtocolChanges, headBlock: 100, wantErr: nil},
		{
			stored:    &ChainConfig{EIP150Block: big.NewInt(10)},
			new:       &ChainConfig{EIP150Block: big.NewInt(20)},
			headBlock: 9,
			wantErr:   nil,
		},
		{
			stored:    AllEthashProtocolChanges,
			new:       &ChainConfig{HomesteadBlock: nil},
			headBlock: 3,
			wantErr: &ConfigCompatError{
				What:          "Homestead fork block",
				StoredBlock:   big.NewInt(0),
				NewBlock:      nil,
				RewindToBlock: 0,
			},
		},
		{
			stored:    AllEthashProtocolChanges,
			new:       &ChainConfig{HomesteadBlock: big.NewInt(1)},
			headBlock: 3,
			wantErr: &ConfigCompatError{
				What:          "Homestead fork block",
				StoredBlock:   big.NewInt(0),
				NewBlock:      big.NewInt(1),
				RewindToBlock: 0,
			},
		},
		{
			stored:    &ChainConfig{HomesteadBlock: big.NewInt(30), EIP150Block: big.NewInt(10)},
			new:       &ChainConfig{HomesteadBlock: big.NewInt(25), EIP150Block: big.NewInt(20)},
			headBlock: 25,
			wantErr: &ConfigCompatError{
				What:          "EIP150 fork block",
				StoredBlock:   big.NewInt(10),
				NewBlock:      big.NewInt(20),
				RewindToBlock: 9,
			},
		},
		{
			stored:    &ChainConfig{ConstantinopleBlock: big.NewInt(30)},
			new:       &ChainConfig{ConstantinopleBlock: big.NewInt(30), PetersburgBlock: big.NewInt(30)},
			headBlock: 40,
			wantErr:   nil,
		},
		{
			stored:    &ChainConfig{ConstantinopleBlock: big.NewInt(30)},
			new:       &ChainConfig{ConstantinopleBlock: big.NewInt(30), PetersburgBlock: big.NewInt(31)},
			headBlock: 40,
			wantErr: &ConfigCompatError{
				What:          "Petersburg fork block",
				StoredBlock:   nil,
				NewBlock:      big.NewInt(31),
				RewindToBlock: 30,
			},
		},
		{
			stored:        &ChainConfig{ShanghaiTime: newUint64(10)},
			new:           &ChainConfig{ShanghaiTime: newUint64(20)},
			headTimestamp: 9,
			wantErr:       nil,
		},
		{
			stored:        &ChainConfig{ShanghaiTime: newUint64(10)},
			new:           &ChainConfig{ShanghaiTime: newUint64(20)},
			headTimestamp: 25,
			wantErr: &ConfigCompatError{
				What:         "Shanghai fork timestamp",
				StoredTime:   newUint64(10),
				NewTime:      newUint64(20),
				RewindToTime: 9,
			},
		},
	}

	for _, test := range tests {
		err := test.stored.CheckCompatible(test.new, test.headBlock, test.headTimestamp)
		if !reflect.DeepEqual(err, test.wantErr) {
			t.Errorf("error mismatch:\nstored: %v\nnew: %v\nheadBlock: %v\nheadTimestamp: %v\nerr: %v\nwant: %v", test.stored, test.new, test.headBlock, test.headTimestamp, err, test.wantErr)
		}
	}
}

func TestConfigRules(t *testing.T) {
	c := &ChainConfig{
		LondonBlock:  new(big.Int),
		ShanghaiTime: newUint64(500),
	}
	var stamp uint64
	if r := c.Rules(big.NewInt(0), true, stamp); r.IsShanghai {
		t.Errorf("expected %v to not be shanghai", stamp)
	}
	stamp = 500
	if r := c.Rules(big.NewInt(0), true, stamp); !r.IsShanghai {
		t.Errorf("expected %v to be shanghai", stamp)
	}
	stamp = math.MaxInt64
	if r := c.Rules(big.NewInt(0), true, stamp); !r.IsShanghai {
		t.Errorf("expected %v to be shanghai", stamp)
	}
}

func TestTimestampCompatError(t *testing.T) {
	require.Equal(t, new(ConfigCompatError).Error(), "")

	errWhat := "Shanghai fork timestamp"
	require.Equal(t, newTimestampCompatError(errWhat, nil, newUint64(1681338455)).Error(),
		"mismatching Shanghai fork timestamp in database (have timestamp nil, want timestamp 1681338455, rewindto timestamp 1681338454)")

	require.Equal(t, newTimestampCompatError(errWhat, newUint64(1681338455), nil).Error(),
		"mismatching Shanghai fork timestamp in database (have timestamp 1681338455, want timestamp nil, rewindto timestamp 1681338454)")

	require.Equal(t, newTimestampCompatError(errWhat, newUint64(1681338455), newUint64(600624000)).Error(),
		"mismatching Shanghai fork timestamp in database (have timestamp 1681338455, want timestamp 600624000, rewindto timestamp 600623999)")

	require.Equal(t, newTimestampCompatError(errWhat, newUint64(0), newUint64(1681338455)).Error(),
		"mismatching Shanghai fork timestamp in database (have timestamp 0, want timestamp 1681338455, rewindto timestamp 0)")
}

// TestZurichBlockPeriod covers the period lookup across the forks that carry one.
func TestZurichBlockPeriod(t *testing.T) {
	cfg := &ChainConfig{
		Clique:      &CliqueConfig{Period: 5, Epoch: 200, Span: 200},
		BaselBlock:  &BaselConfig{Block: big.NewInt(100), Period: 3},
		ZurichBlock: &ZurichConfig{Block: big.NewInt(200), Period: 1},
	}
	for _, tt := range []struct {
		number uint64
		want   uint64
	}{
		{number: 0, want: 5},   // genesis Clique period
		{number: 99, want: 5},  // one block before Basel
		{number: 100, want: 3}, // Basel activation
		{number: 199, want: 3}, // one block before Zurich
		{number: 200, want: 1}, // Zurich activation
		{number: 5000, want: 1},
	} {
		number := new(big.Int).SetUint64(tt.number)
		if have := cfg.GetBlockPeriod(number); have != tt.want {
			t.Errorf("block #%d: period %d, want %d", tt.number, have, tt.want)
		}
		if have, want := cfg.IsZurich(number), tt.number >= 200; have != want {
			t.Errorf("block #%d: IsZurich %v, want %v", tt.number, have, want)
		}
	}

	// A Zurich entry without a period must not shadow the period in force.
	noPeriod := &ChainConfig{
		Clique:      &CliqueConfig{Period: 5},
		BaselBlock:  &BaselConfig{Block: big.NewInt(100), Period: 3},
		ZurichBlock: &ZurichConfig{Block: big.NewInt(200)},
	}
	if have := noPeriod.GetBlockPeriod(big.NewInt(300)); have != 3 {
		t.Errorf("Zurich without a period: have %d, want the Basel period 3", have)
	}

	// Without Clique there is no period to report.
	noClique := &ChainConfig{ZurichBlock: &ZurichConfig{Block: big.NewInt(0), Period: 1}}
	if have := noClique.GetBlockPeriod(big.NewInt(1)); have != 0 {
		t.Errorf("chain without Clique: have %d, want 0", have)
	}
}

// TestZurichCompatible checks that a node disagreeing on the stored Zurich fork
// block refuses to start.
func TestZurichCompatible(t *testing.T) {
	stored := &ChainConfig{
		Clique:      &CliqueConfig{Period: 3},
		ZurichBlock: &ZurichConfig{Block: big.NewInt(100), Period: 1},
	}
	same := &ChainConfig{
		Clique:      &CliqueConfig{Period: 3},
		ZurichBlock: &ZurichConfig{Block: big.NewInt(100), Period: 1},
	}
	if err := stored.CheckCompatible(same, 150, 0); err != nil {
		t.Fatalf("identical configs reported incompatible: %v", err)
	}

	moved := &ChainConfig{
		Clique:      &CliqueConfig{Period: 3},
		ZurichBlock: &ZurichConfig{Block: big.NewInt(120), Period: 1},
	}
	want := &ConfigCompatError{
		What:          "Zurich fork block",
		StoredBlock:   big.NewInt(100),
		NewBlock:      big.NewInt(120),
		RewindToBlock: 99,
	}
	if err := stored.CheckCompatible(moved, 150, 0); !reflect.DeepEqual(err, want) {
		t.Errorf("moved fork block:\nerr:  %v\nwant: %v", err, want)
	}

	// Dropping the entry is just as incompatible.
	dropped := &ChainConfig{Clique: &CliqueConfig{Period: 3}}
	if err := stored.CheckCompatible(dropped, 150, 0); err == nil {
		t.Error("dropped fork entry reported compatible")
	}

	// Ahead of the head the fork may still move.
	if err := stored.CheckCompatible(moved, 50, 0); err != nil {
		t.Errorf("fork move ahead of head reported incompatible: %v", err)
	}
}

// TestZurichGenesisJSON covers the genesis wiring: a zurichBlock entry decodes,
// keeps the fork ordering valid and round-trips.
func TestZurichGenesisJSON(t *testing.T) {
	const spec = `{
		"chainId": 25925,
		"homesteadBlock": 0,
		"eip150Block": 0,
		"eip155Block": 0,
		"eip158Block": 0,
		"byzantiumBlock": 0,
		"constantinopleBlock": 0,
		"petersburgBlock": 0,
		"istanbulBlock": 0,
		"baselBlock": {"block": 100, "period": 3},
		"zurichBlock": {"block": 200, "period": 1},
		"berlinBlock": 300,
		"londonBlock": 300,
		"clique": {"period": 5, "epoch": 200, "span": 200}
	}`
	var cfg ChainConfig
	if err := json.Unmarshal([]byte(spec), &cfg); err != nil {
		t.Fatalf("failed to decode chain config: %v", err)
	}
	if cfg.ZurichBlock == nil || cfg.ZurichBlock.Block.Cmp(big.NewInt(200)) != 0 || cfg.ZurichBlock.Period != 1 {
		t.Fatalf("zurichBlock decoded as %+v", cfg.ZurichBlock)
	}
	if err := cfg.CheckConfigForkOrder(); err != nil {
		t.Errorf("fork ordering rejected: %v", err)
	}
	if have := cfg.GetBlockPeriod(big.NewInt(250)); have != 1 {
		t.Errorf("period after the fork: have %d, want 1", have)
	}

	// Re-encoding must keep the entry, so a stored config and one loaded from
	// genesis compare equal.
	blob, err := json.Marshal(&cfg)
	if err != nil {
		t.Fatalf("failed to encode chain config: %v", err)
	}
	var back ChainConfig
	if err := json.Unmarshal(blob, &back); err != nil {
		t.Fatalf("failed to decode re-encoded chain config: %v", err)
	}
	if err := cfg.CheckCompatible(&back, 250, 0); err != nil {
		t.Errorf("round-tripped config reported incompatible: %v", err)
	}
}
