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

package rawdb

import (
	"bytes"
	"math/big"
	"os"
	"path/filepath"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/memorydb"
	"github.com/ethereum/go-ethereum/rlp"
)

// TestMigrateLegacyDifficulty checks that the total difficulties stored in the
// legacy freezer table are moved into the key-value store on open, and that
// the table is removed afterwards.
func TestMigrateLegacyDifficulty(t *testing.T) {
	const items = 10000

	var (
		dir    = t.TempDir()
		chain  = filepath.Join(dir, ChainFreezerName)
		hashes = make([]common.Hash, items)
		tds    = make([][]byte, items)
	)
	for i := range hashes {
		hashes[i] = crypto.Keccak256Hash(big.NewInt(int64(i)).Bytes())
		tds[i], _ = rlp.EncodeToBytes(big.NewInt(int64(2*i + 1)))
	}
	// Write the chain freezer and the legacy table the way an old release did
	frdb, err := newChainFreezer(chain, "", "", false)
	if err != nil {
		t.Fatal(err)
	}
	_, err = frdb.ModifyAncients(func(op ethdb.AncientWriteOp) error {
		for i := uint64(0); i < items; i++ {
			for _, kind := range []string{ChainFreezerHeaderTable, ChainFreezerBodiesTable, ChainFreezerReceiptTable} {
				if err := op.AppendRaw(kind, i, []byte{byte(i)}); err != nil {
					return err
				}
			}
			if err := op.AppendRaw(ChainFreezerHashTable, i, hashes[i][:]); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := frdb.Close(); err != nil {
		t.Fatal(err)
	}
	table, err := newFreezerTable(chain, legacyDifficultyTable, freezerTableConfig{noSnappy: true}, false)
	if err != nil {
		t.Fatal(err)
	}
	batch := table.newBatch()
	for i := uint64(0); i < items; i++ {
		if err := batch.AppendRaw(i, tds[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := batch.commit(); err != nil {
		t.Fatal(err)
	}
	if err := table.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(chain, legacyDifficultyTable+".meta")); err != nil {
		t.Fatal(err)
	}
	// Open the database, the migration is expected to run
	db, err := Open(memorydb.New(), OpenOptions{Ancient: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	for i := uint64(0); i < items; i++ {
		if have := ReadTdRLP(db, hashes[i], i); !bytes.Equal(have, tds[i]) {
			t.Fatalf("td mismatch at #%d: have %x, want %x", i, have, tds[i])
		}
	}
	if td := ReadTd(db, hashes[items-1], items-1); td == nil || td.Int64() != 2*(items-1)+1 {
		t.Fatalf("decoded td mismatch: have %v", td)
	}
	left, _ := filepath.Glob(filepath.Join(chain, legacyDifficultyTable+".*"))
	if len(left) != 0 {
		t.Fatalf("legacy table not removed: %v", left)
	}
	if frozen, _ := db.Ancients(); frozen != items {
		t.Fatalf("chain freezer changed: have %d items, want %d", frozen, items)
	}
}
