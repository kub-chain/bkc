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

package forkid

import (
	"hash/crc32"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/params"
)

// TestBKCForks checks which BKC hardforks enter the fork ID:
// Zurich does, Basel does not. erigon's TestBKCForks (p2p/forkid) uses the same
// config, genesis hash and expected IDs, so a mismatch between the two clients
// fails one of the two tests.
func TestBKCForks(t *testing.T) {
	t.Parallel()
	config := &params.ChainConfig{
		ChainID:             big.NewInt(25925),
		HomesteadBlock:      big.NewInt(0),
		EIP150Block:         big.NewInt(0),
		EIP155Block:         big.NewInt(0),
		EIP158Block:         big.NewInt(0),
		ByzantiumBlock:      big.NewInt(0),
		ConstantinopleBlock: big.NewInt(0),
		PetersburgBlock:     big.NewInt(0),
		IstanbulBlock:       big.NewInt(0),
		ErawanBlock:         big.NewInt(100),
		ChaophrayaBlock:     big.NewInt(200),
		LausanneBlock:       big.NewInt(300),
		BaselBlock:          &params.BaselConfig{Block: big.NewInt(400)},
		ZurichBlock:         &params.ZurichConfig{Block: big.NewInt(500)},
	}
	forks, _ := gatherForks(config, 0)
	if want := []uint64{100, 200, 300, 500}; !slices.Equal(forks, want) {
		t.Fatalf("block forks: have %v, want %v (Basel excluded, Zurich included)", forks, want)
	}
	genesis := common.HexToHash("0x1111111111111111111111111111111111111111111111111111111111111111")
	idAt := func(head uint64) ID {
		hash := crc32.ChecksumIEEE(genesis[:])
		for _, fork := range forks {
			if fork > head {
				return ID{Hash: checksumToBytes(hash), Next: fork}
			}
			hash = checksumUpdate(hash, fork)
		}
		return ID{Hash: checksumToBytes(hash), Next: 0}
	}
	for _, tt := range []struct {
		head uint64
		want ID
	}{
		{499, ID{Hash: checksumToBytes(0xf2a7c08a), Next: 500}},
		{500, ID{Hash: checksumToBytes(0xfee2fcdf), Next: 0}},
	} {
		if have := idAt(tt.head); have != tt.want {
			t.Errorf("head %d: have %x/%d, want %x/%d", tt.head, have.Hash, have.Next, tt.want.Hash, tt.want.Next)
		}
	}
}
