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
	"errors"
	"math/big"
	"reflect"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// changeField gives a header field another value, setting it when it is nil.
func changeField(t *testing.T, name string, v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		next := reflect.New(v.Type().Elem())
		if n, ok := next.Interface().(*big.Int); ok {
			if !v.IsNil() {
				n.Set(v.Interface().(*big.Int))
			}
			n.Add(n, common.Big1)
		} else {
			if !v.IsNil() {
				next.Elem().Set(v.Elem())
			}
			changeField(t, name, next.Elem())
		}
		v.Set(next)
	case reflect.Uint64:
		v.SetUint(v.Uint() + 1)
	case reflect.Array:
		changeField(t, name, v.Index(0))
	case reflect.Uint8:
		v.SetUint(v.Uint() ^ 1)
	case reflect.Slice:
		if v.Len() == 0 {
			v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		}
		changeField(t, name, v.Index(0))
	default:
		t.Fatalf("%s: unhandled kind %v", name, v.Kind())
	}
}

// TestHeaderFieldsSealedOrRejected walks every field of types.Header: changing
// it has to change the seal hash, or make verifyHeader reject the header, so
// that a new field cannot be left out of both.
func TestHeaderFieldsSealedOrRejected(t *testing.T) {
	t.Run("before Amsterdam", func(t *testing.T) { testHeaderFieldsSealedOrRejected(t, nil) })
	t.Run("from Amsterdam", func(t *testing.T) { testHeaderFieldsSealedOrRejected(t, new(uint64)) })
}

func testHeaderFieldsSealedOrRejected(t *testing.T, amsterdamTime *uint64) {
	config := &params.ChainConfig{
		ChainID:       big.NewInt(25925),
		LondonBlock:   big.NewInt(0),
		ShanghaiTime:  new(uint64),
		CancunTime:    new(uint64),
		PragueTime:    new(uint64),
		AmsterdamTime: amsterdamTime,
		Clique:        &params.CliqueConfig{Period: 3, Epoch: 200, Span: 200},
	}
	engine := New(config, rawdb.NewMemoryDatabase(), nil, nil)
	chain := &stubChain{config: config}

	newHeader := func() *types.Header {
		return &types.Header{
			Number:           big.NewInt(10),
			UncleHash:        types.EmptyUncleHash,
			Difficulty:       new(big.Int).Set(diffInTurn),
			GasLimit:         30_000_000,
			Extra:            make([]byte, extraVanity+extraSeal),
			BaseFee:          big.NewInt(params.InitialBaseFee),
			WithdrawalsHash:  &types.EmptyWithdrawalsHash,
			BlobGasUsed:      new(uint64),
			ExcessBlobGas:    new(uint64),
			ParentBeaconRoot: new(common.Hash),
			RequestsHash:     &types.EmptyRequestsHash,
		}
	}
	// The unchanged header passes every check of its own fields and stops at the
	// parent lookup, which stubChain never answers.
	if err := engine.verifyHeader(chain, newHeader(), nil); !errors.Is(err, consensus.ErrUnknownAncestor) {
		t.Fatalf("unchanged header: have %v, want %v", err, consensus.ErrUnknownAncestor)
	}
	sealHash := SealHash(newHeader())

	fields := reflect.TypeOf(types.Header{})
	for i := 0; i < fields.NumField(); i++ {
		name := fields.Field(i).Name
		header := newHeader()
		changeField(t, name, reflect.ValueOf(header).Elem().Field(i))
		if SealHash(header) != sealHash {
			continue
		}
		if err := engine.verifyHeader(chain, header, nil); err == nil || errors.Is(err, consensus.ErrUnknownAncestor) {
			t.Errorf("%s is neither sealed nor rejected: %v", name, err)
		}
	}
	// Setting both Amsterdam fields together is no way around it.
	header := newHeader()
	header.BlockAccessListHash, header.SlotNumber = new(common.Hash), new(uint64)
	if err := engine.verifyHeader(chain, header, nil); err == nil || errors.Is(err, consensus.ErrUnknownAncestor) {
		t.Errorf("header with both Amsterdam fields is not rejected: %v", err)
	}
}
