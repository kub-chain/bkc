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
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
)

// legacyDifficultyTable is the name of the freezer table in which old releases
// stored the total difficulty of the frozen blocks.
const legacyDifficultyTable = "diffs"

// migrateLegacyDifficulty moves the total difficulties out of the legacy freezer
// table into the key-value store, which is the only place they are read from.
// Without it, the blocks frozen by an old release have no total difficulty.
//
// The legacy table is removed once all entries are persisted, so its presence
// marks an unfinished migration and an interrupted run is simply redone.
func migrateLegacyDifficulty(db ethdb.KeyValueStore, frdb *chainFreezer, dir string) error {
	index := filepath.Join(dir, legacyDifficultyTable+".ridx")
	if dir == "" || !common.FileExist(index) {
		return nil
	}
	table, err := newFreezerTable(dir, legacyDifficultyTable, freezerTableConfig{noSnappy: true}, false)
	if err != nil {
		return fmt.Errorf("failed to open legacy difficulty table: %v", err)
	}
	var (
		first  = table.itemOffset.Load()
		last   = table.items.Load() // exclusive
		start  = time.Now()
		logged = time.Now()
		batch  = db.NewBatch()
	)
	if frozen, _ := frdb.Ancients(); frozen < last {
		last = frozen
	}
	log.Info("Migrating legacy total difficulties", "first", first, "count", last-first)

	for number := first; number < last; {
		tds, err := table.RetrieveItems(number, min(last-number, 4096), 0)
		if err != nil {
			table.Close()
			return fmt.Errorf("failed to read legacy difficulty #%d: %v", number, err)
		}
		hashes, err := frdb.AncientRange(ChainFreezerHashTable, number, uint64(len(tds)), 0)
		if err != nil || len(hashes) != len(tds) {
			table.Close()
			return fmt.Errorf("failed to read frozen hashes at #%d: %v", number, err)
		}
		for i, td := range tds {
			if err := batch.Put(headerTDKey(number+uint64(i), common.BytesToHash(hashes[i])), td); err != nil {
				table.Close()
				return err
			}
		}
		number += uint64(len(tds))

		if batch.ValueSize() >= ethdb.IdealBatchSize {
			if err := batch.Write(); err != nil {
				table.Close()
				return err
			}
			batch.Reset()
		}
		if time.Since(logged) > 8*time.Second {
			log.Info("Migrating legacy total difficulties", "number", number, "remaining", last-number, "elapsed", common.PrettyDuration(time.Since(start)))
			logged = time.Now()
		}
	}
	if err := batch.Write(); err != nil {
		table.Close()
		return err
	}
	// Persist the entries before dropping their only other copy
	if err := db.SyncKeyValue(); err != nil {
		table.Close()
		return err
	}
	if err := table.Close(); err != nil {
		return err
	}
	files, err := filepath.Glob(filepath.Join(dir, legacyDifficultyTable+".*"))
	if err != nil {
		return err
	}
	for _, file := range files {
		if err := os.Remove(file); err != nil {
			return err
		}
	}
	log.Info("Migrated legacy total difficulties", "count", last-first, "elapsed", common.PrettyDuration(time.Since(start)))
	return nil
}
