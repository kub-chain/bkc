// Copyright 2025 The go-ethereum Authors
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

package txpool

import (
	"crypto/ecdsa"
	"errors"
	"math"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

func TestValidateTransactionEIP2681(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}

	head := &types.Header{
		Number:     big.NewInt(1),
		GasLimit:   5000000,
		Time:       1,
		Difficulty: big.NewInt(1),
	}

	signer := types.LatestSigner(params.TestChainConfig)

	// Create validation options
	opts := &ValidationOptions{
		Config:       params.TestChainConfig,
		Accept:       0xFF, // Accept all transaction types
		MaxSize:      32 * 1024,
		MaxBlobCount: 6,
		MinTip:       big.NewInt(0),
	}

	tests := []struct {
		name    string
		nonce   uint64
		wantErr error
	}{
		{
			name:    "normal nonce",
			nonce:   42,
			wantErr: nil,
		},
		{
			name:    "max allowed nonce (2^64-2)",
			nonce:   math.MaxUint64 - 1,
			wantErr: nil,
		},
		{
			name:    "EIP-2681 nonce overflow (2^64-1)",
			nonce:   math.MaxUint64,
			wantErr: core.ErrNonceMax,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tx := createTestTransaction(key, tt.nonce)
			err := ValidateTransaction(tx, head, signer, opts)

			if tt.wantErr == nil {
				if err != nil {
					t.Errorf("ValidateTransaction() error = %v, wantErr nil", err)
				}
			} else {
				if err == nil {
					t.Errorf("ValidateTransaction() error = nil, wantErr %v", tt.wantErr)
				} else if !errors.Is(err, tt.wantErr) {
					t.Errorf("ValidateTransaction() error = %v, wantErr %v", err, tt.wantErr)
				}
			}
		})
	}
}

// createTestTransaction creates a basic transaction for testing
func createTestTransaction(key *ecdsa.PrivateKey, nonce uint64) *types.Transaction {
	to := common.HexToAddress("0x0000000000000000000000000000000000000001")

	txdata := &types.LegacyTx{
		Nonce:    nonce,
		To:       &to,
		Value:    big.NewInt(1000),
		Gas:      21000,
		GasPrice: big.NewInt(1),
		Data:     nil,
	}

	tx := types.NewTx(txdata)
	signedTx, _ := types.SignTx(tx, types.HomesteadSigner{}, key)
	return signedTx
}

// TestValidateTransactionBlobsDisabled checks that a chain running the blob
// forks with blobs disabled (max blobs 0, as BKC schedules it in genesis)
// refuses blob transactions at the pool gate, while a chain with a blob market
// lets them through to the blob-specific checks.
func TestValidateTransactionBlobsDisabled(t *testing.T) {
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	head := &types.Header{
		Number:     big.NewInt(1),
		GasLimit:   30_000_000,
		Time:       1,
		Difficulty: common.Big0, // merged, so the Cancun rules apply
		BaseFee:    big.NewInt(1),
	}
	newOpts := func(config *params.ChainConfig) *ValidationOptions {
		return &ValidationOptions{Config: config, Accept: 0xFF, MaxSize: 32 * 1024, MaxBlobCount: 6, MinTip: big.NewInt(0)}
	}
	blobTx := func(config *params.ChainConfig) *types.Transaction {
		tx, err := types.SignNewTx(key, types.LatestSigner(config), &types.BlobTx{
			ChainID:    uint256.MustFromBig(config.ChainID),
			GasTipCap:  uint256.NewInt(1),
			GasFeeCap:  uint256.NewInt(1),
			Gas:        21000,
			To:         common.Address{1},
			BlobFeeCap: uint256.NewInt(1),
			BlobHashes: []common.Hash{{1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return tx
	}
	noBlobs := &params.BlobConfig{Target: 0, Max: 0, UpdateFraction: 5007716}
	disabled := *params.MergedTestChainConfig
	disabled.BlobScheduleConfig = &params.BlobScheduleConfig{Cancun: noBlobs, Prague: noBlobs, Osaka: noBlobs}
	if err := ValidateTransaction(blobTx(&disabled), head, types.LatestSigner(&disabled), newOpts(&disabled)); !errors.Is(err, core.ErrTxTypeNotSupported) {
		t.Fatalf("blobs disabled: have %v, want %v", err, core.ErrTxTypeNotSupported)
	}
	enabled := params.MergedTestChainConfig
	if err := ValidateTransaction(blobTx(enabled), head, types.LatestSigner(enabled), newOpts(enabled)); errors.Is(err, core.ErrTxTypeNotSupported) {
		t.Fatalf("blobs enabled: unexpectedly rejected as unsupported type: %v", err)
	}
}
