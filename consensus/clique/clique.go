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

// Package clique implements the proof-of-authority consensus engine.
package clique

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ethereum/go-ethereum/accounts"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/common/lru"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/clique/ctypes"
	"github.com/ethereum/go-ethereum/consensus/clique/hardfork"
	"github.com/ethereum/go-ethereum/consensus/clique/hardfork/basel"
	"github.com/ethereum/go-ethereum/consensus/clique/hardfork/lausanne"
	"github.com/ethereum/go-ethereum/consensus/clique/utils"
	"github.com/ethereum/go-ethereum/consensus/misc"
	"github.com/ethereum/go-ethereum/consensus/misc/eip1559"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/systemcontracts"
	"github.com/ethereum/go-ethereum/core/tracing"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/crypto/keccak"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/params"
	"github.com/ethereum/go-ethereum/rlp"
	"github.com/ethereum/go-ethereum/trie"
	"github.com/holiman/uint256"
)

const (
	checkpointInterval    = 1024                   // Number of blocks after which to save the vote snapshot to the database
	inmemorySnapshots     = 128                    // Number of recent vote snapshots to keep in memory
	inmemorySignatures    = 4096                   // Number of recent block signatures to keep in memory
	inmemoryKIP1559Params = 128                    // Number of recent blocks to keep the KIP-1559 parameters of their child for
	wiggleTime            = 100 * time.Millisecond // Random delay for out-of-turn signers

	// inturnLateMargin is the head start a late in-turn block needs over the
	// backup's release to still reach the backup and make it stand down. From
	// Zurich an in-turn block that would go out later than that is held back
	// until the backup block shows up (see Seal).
	inturnLateMargin = 300 * time.Millisecond
	// inturnLatePoll is how often a held-back in-turn signer checks the chain
	// for the backup block.
	inturnLatePoll = 20 * time.Millisecond

	validatorBytesLength = 40 // Validator has 20 bytes for an address and 20 for a power
	contractBytesLength  = 60 // Bytes length of 3 PoSA contracts (20 each)
	totalPosContracts    = 3  // Number of PoSA contracts checked when retrieving from the validator set contract
)

// SignerFn is a signer callback function to request a header to be signed by a
// backing account.
type SignerFn func(accounts.Account, string, []byte) ([]byte, error)

// Clique proof-of-authority protocol constants.
// Also included PoS constants.
var (
	epochLength = uint64(30000) // Default number of blocks after which to checkpoint and reset the pending votes

	extraVanity = 32                     // Fixed number of extra-data prefix bytes reserved for signer vanity
	extraSeal   = crypto.SignatureLength // Fixed number of extra-data suffix bytes reserved for signer seal

	nonceAuthVote = hexutil.MustDecode("0xffffffffffffffff") // Magic nonce number to vote on adding a new signer
	nonceDropVote = hexutil.MustDecode("0x0000000000000000") // Magic nonce number to vote on removing a signer.

	uncleHash = types.CalcUncleHash(nil) // Always Keccak256(RLP([])) as uncles are meaningless outside of PoW.

	diffInTurn = big.NewInt(2) // Block difficulty for in-turn signatures
	diffNoTurn = big.NewInt(1) // Block difficulty for out-of-turn signatures
)

// Various error messages to mark blocks invalid. These should be private to
// prevent engine specific errors from being referenced in the remainder of the
// codebase, inherently breaking if the engine is swapped out. Please put common
// error types into the consensus package.
var (
	// errUnknownBlock is returned when the list of signers is requested for a block
	// that is not part of the local blockchain.
	errUnknownBlock = errors.New("unknown block")

	// errInvalidCheckpointBeneficiary is returned if a checkpoint/epoch transition
	// block has a beneficiary set to non-zeroes.
	errInvalidCheckpointBeneficiary = errors.New("beneficiary in checkpoint block non-zero")

	// errInvalidVote is returned if a nonce value is something else that the two
	// allowed constants of 0x00..0 or 0xff..f.
	errInvalidVote = errors.New("vote nonce not 0x00..0 or 0xff..f")

	// errInvalidCheckpointVote is returned if a checkpoint/epoch transition block
	// has a vote nonce set to non-zeroes.
	errInvalidCheckpointVote = errors.New("vote nonce in checkpoint block non-zero")

	// errMissingVanity is returned if a block's extra-data section is shorter than
	// 32 bytes, which is required to store the signer vanity.
	errMissingVanity = errors.New("extra-data 32 byte vanity prefix missing")

	// errMissingSignature is returned if a block's extra-data section doesn't seem
	// to contain a 65 byte secp256k1 signature.
	errMissingSignature = errors.New("extra-data 65 byte signature suffix missing")

	// errExtraSigners is returned if non-checkpoint block contain signer data in
	// their extra-data fields.
	errExtraSigners = errors.New("non-checkpoint block contains extra signer list")

	// errInvalidCheckpointSigners is returned if a checkpoint block contains an
	// invalid list of signers (i.e. non divisible by 20 bytes).
	errInvalidCheckpointSigners = errors.New("invalid signer list on checkpoint block")

	// errMismatchingCheckpointSigners is returned if a checkpoint block contains a
	// list of signers different than the one the local node calculated.
	errMismatchingCheckpointSigners = errors.New("mismatching signer list on checkpoint block")

	// errMismatchingConsensusExtraData is returned if a span block contains a
	// list of validators and system addresses different than the one the local node calculated.
	errMismatchingConsensusExtraData = errors.New("mismatching consensus extra data on span block")

	// errInvalidMixDigest is returned if a block's mix digest is non-zero.
	errInvalidMixDigest = errors.New("non-zero mix digest")

	// errInvalidUncleHash is returned if a block contains an non-empty uncle list.
	errInvalidUncleHash = errors.New("non empty uncle hash")

	// errInvalidDifficulty is returned if the difficulty of a block neither 1 or 2.
	errInvalidDifficulty = errors.New("invalid difficulty")

	// errWrongDifficulty is returned if the difficulty of a block doesn't match the
	// turn of the signer.
	errWrongDifficulty = errors.New("wrong difficulty")

	// errInvalidTimestamp is returned if the timestamp of a block is lower than
	// the previous block's timestamp + the minimum block period.
	errInvalidTimestamp = errors.New("invalid timestamp")

	// errInvalidVotingChain is returned if an authorization list is attempted to
	// be modified via out-of-range or non-contiguous headers.
	errInvalidVotingChain = errors.New("invalid voting chain")

	// errUnauthorizedSigner is returned if a header is signed by a non-authorized entity.
	errUnauthorizedSigner = errors.New("unauthorized signer")

	// errCoinbaseNotSigner is returned if a Zurich PoSA header names an account
	// other than its signer as the coinbase.
	errCoinbaseNotSigner = errors.New("coinbase is not the signer")

	// errRecentlySigned is returned if a header is signed by an authorized entity
	// that already signed a header recently, thus is temporarily not allowed to.
	errRecentlySigned = errors.New("recently signed")

	// errMismatchingSpanValidators is returned if a span block contains a
	// list of validators different than the one the local node calculated.
	errMismatchingSpanValidators = errors.New("mismatching validator list on span block")

	// errGetSnapshotFailed is returned when retrieving the snapshot fails.
	errGetSnapshotFailed = errors.New("fail to get the snapshot")

	// errInvalidSpan is returned when the committed span is invalid.
	errInvalidSpan = errors.New("invalid span")

	// errNoEligibleValidators is returned when the validator-set contract has
	// no eligible validator to choose the next span from.
	errNoEligibleValidators = errors.New("no eligible validators")

	// errUnexpectedSystemTx is returned if a block carries a system transaction
	// that none of the block's system calls consumed.
	errUnexpectedSystemTx = errors.New("unexpected system transaction")

	// errCoinbaseSystemCall is returned if a block carries a user transaction of
	// its coinbase that calls a StakeManager function kept for system transactions.
	errCoinbaseSystemCall = errors.New("coinbase calls a system function in a user transaction")

	// errCoinbaseDelegated is returned if the coinbase of a block has code, which
	// for a signer is an EIP-7702 delegation.
	errCoinbaseDelegated = errors.New("coinbase has code")

	// errMismatchingEIP1559Params is returned if a block's vanity carries KIP-1559
	// parameters other than the ones StakeManager has at its parent.
	errMismatchingEIP1559Params = errors.New("mismatching KIP-1559 parameters in extra-data")
)

// ecrecover extracts the Ethereum account address from a signed header.
func ecrecover(header *types.Header, sigcache *sigLRU) (common.Address, error) {
	// If the signature's already cached, return that
	hash := header.Hash()
	if address, known := sigcache.Get(hash); known {
		return address, nil
	}
	// Retrieve the signature from the header extra-data
	if len(header.Extra) < extraSeal {
		return common.Address{}, errMissingSignature
	}
	signature := header.Extra[len(header.Extra)-extraSeal:]

	// Recover the public key and the Ethereum address
	pubkey, err := crypto.Ecrecover(SealHash(header).Bytes(), signature)
	if err != nil {
		return common.Address{}, err
	}
	var signer common.Address
	copy(signer[:], crypto.Keccak256(pubkey[1:])[12:])

	sigcache.Add(hash, signer)
	return signer, nil
}

// secp256k1HalfN is half the order of the secp256k1 curve, rounded down.
var secp256k1HalfN = new(big.Int).Rsh(crypto.S256().Params().N, 1)

// HasStrictSeal reports whether the s value of a header's seal is in the lower
// half of the curve order, the form the signer produces and EIP-2 requires of
// transactions. It does not check the seal otherwise: a header too short to
// carry one passes, header verification rejects it.
func HasStrictSeal(header *types.Header) bool {
	if len(header.Extra) < extraSeal {
		return true
	}
	seal := header.Extra[len(header.Extra)-extraSeal:]
	return new(big.Int).SetBytes(seal[32:64]).Cmp(secp256k1HalfN) <= 0
}

// Clique is the proof-of-authority consensus engine proposed to support the
// Ethereum testnet following the Ropsten attacks.
type Clique struct {
	config *params.ChainConfig // Consensus engine configuration parameters
	db     ethdb.Database      // Database to store and retrieve snapshot checkpoints

	recents    *lru.Cache[common.Hash, *Snapshot] // Snapshots for recent block to speed up reorgs
	signatures *sigLRU                            // Signatures of recent blocks to speed up mining

	// KIP-1559 parameters of the child of a block, by the block's hash. Only
	// complete reads are kept: a read that failed is retried next time.
	kip1559 *lru.Cache[common.Hash, consensus.EIP1559Params]

	proposals map[common.Address]bool // Current list of proposals we are pushing

	signer         types.Signer      // Transaction signer for system-tx sender recovery
	val            common.Address    // Ethereum address of the signing key
	signFn         SignerFn          // Signer function to authorize hashes with
	signTxFn       ctypes.SignerTxFn // Signer function for system transactions
	contractClient ContractClient    // Client for PoSA smart-contract calls
	ethAPI         EthAPI            // Ethereum API for read-only contract queries
	lock           sync.RWMutex      // Protects the val, signFn, signTxFn, and proposals fields

	zurichActivationLogged atomic.Bool // Whether the Zurich activation banner has been printed

	// The fields below are for testing only
	fakeDiff bool // Skip difficulty verifications
}

// New creates a Clique proof-of-authority consensus engine with the initial
// signers set to the ones provided by the user.
func New(config *params.ChainConfig, db ethdb.Database, ethAPI EthAPI, contractClient ContractClient) *Clique {
	// Deep-copy the CliqueConfig so defaults can be set without mutating the original
	cliqConf := *config.Clique
	if cliqConf.Epoch == 0 {
		cliqConf.Epoch = epochLength
	}
	newConf := *config
	newConf.Clique = &cliqConf

	// Allocate the snapshot caches and create the engine
	recents := lru.NewCache[common.Hash, *Snapshot](inmemorySnapshots)
	signatures := lru.NewCache[common.Hash, common.Address](inmemorySignatures)

	return &Clique{
		config:         &newConf,
		db:             db,
		recents:        recents,
		signatures:     signatures,
		kip1559:        lru.NewCache[common.Hash, consensus.EIP1559Params](inmemoryKIP1559Params),
		proposals:      make(map[common.Address]bool),
		signer:         types.NewEIP155Signer(newConf.ChainID),
		ethAPI:         ethAPI,
		contractClient: contractClient,
	}
}

func (c *Clique) isToSystemContract(to common.Address, snap *Snapshot) bool {
	// Reject zero address early: unset config fields default to zero, and we
	// must not classify user txs to 0x000...000 as system transactions.
	if to == (common.Address{}) {
		return false
	}
	// Direct comparisons, not a map: this is reached per transaction on the
	// import path, and building a 4-entry map here would allocate every call.
	return to == c.config.Clique.ValidatorContractV2 ||
		to == c.config.Clique.ValidatorContract ||
		to == snap.SystemContracts.StakeManager ||
		to == snap.SystemContracts.SlashManager
}

// IsSystemTransaction implements consensus.PoSA, returning true for zero-gas
// coinbase→system-contract transactions injected by the engine.
//
// This runs for every transaction of every imported block, so the checks are
// ordered cheapest-and-most-selective first and the hot path (a normal user
// transaction) must not allocate:
//
//   - Gas price is the most selective filter — a system tx always has zero gas
//     price and virtually no user tx does. GasFeeCapIntCmp reads the inner
//     big.Int directly, and gasFeeCap() equals gasPrice() for every transaction
//     type, so this is exactly GasPrice()==0 but without the defensive heap
//     copy that tx.GasPrice() and tx.To() each allocate per call. ~All traffic
//     is rejected here in one comparison, before any address copy, snapshot
//     lookup, or signature recovery.
//   - types.Sender is a full ECDSA recovery on a cache miss and, using the
//     engine's own signer, evicts the sender the processor cached under the
//     fork signer — forcing a second recovery downstream. It runs last, only
//     for zero-gas-price txs already confirmed to target a system contract.
func (c *Clique) IsSystemTransaction(tx *types.Transaction, header *types.Header, chain consensus.ChainHeaderReader) (bool, error) {
	if tx.GasFeeCapIntCmp(common.Big0) != 0 {
		return false, nil
	}
	to := tx.To()
	if to == nil {
		return false, nil
	}
	snap, err := c.snapshot(chain, header.Number.Uint64()-1, header.ParentHash, nil)
	if err != nil {
		return false, errGetSnapshotFailed
	}
	if !c.isToSystemContract(*to, snap) {
		return false, nil
	}
	sender, err := types.Sender(c.signer, tx)
	if err != nil {
		return false, errors.New("UnAuthorized transaction")
	}
	return sender == header.Coinbase, nil
}

// Selectors of the StakeManager functions guarded by onlyCoinbase alone.
var (
	selDistributeReward = [4]byte{0x8f, 0x73, 0xc5, 0xae} // distributeReward()
	selInitialSuperNode = [4]byte{0x51, 0x5b, 0x5c, 0xff} // initialSuperNode(uint256,address)
	selInitKIP1559      = [4]byte{0xc4, 0x2f, 0x69, 0xb0} // initKIP1559(uint256,uint256,uint256,uint16,uint256,uint256)
)

// IsCoinbaseSystemCall implements consensus.PoSA. From Zurich, a user
// transaction may not be sent by the block's coinbase to StakeManager calling
// distributeReward, initialSuperNode or initKIP1559, and may not carry an
// EIP-7702 authorization signed by the coinbase; the coinbase of a Zurich block
// must have no code, which Finalize checks. These functions are reserved for
// the block's system transactions. A block breaking the rule is invalid, and
// the miner leaves such a transaction out. A transaction that cannot be checked
// because the parent snapshot is missing is reported as well.
func (c *Clique) IsCoinbaseSystemCall(tx *types.Transaction, header *types.Header, chain consensus.ChainHeaderReader) bool {
	if !c.config.IsZurich(header.Number) {
		return false
	}
	for _, auth := range tx.SetCodeAuthorizations() {
		if authority, err := auth.Authority(); err == nil && authority == header.Coinbase {
			return true
		}
	}
	to, data := tx.To(), tx.Data()
	if to == nil || len(data) < 4 {
		return false
	}
	switch [4]byte(data[:4]) {
	case selDistributeReward, selInitialSuperNode, selInitKIP1559:
	default:
		return false
	}
	sender, err := types.Sender(types.LatestSigner(c.config), tx)
	if err != nil || sender != header.Coinbase {
		return false
	}
	snap, err := c.snapshot(chain, header.Number.Uint64()-1, header.ParentHash, nil)
	return err != nil || *to == snap.SystemContracts.StakeManager
}

// Author implements consensus.Engine, returning the Ethereum address recovered
// from the signature in the header's extra-data section.
func (c *Clique) Author(header *types.Header) (common.Address, error) {
	return ecrecover(header, c.signatures)
}

// VerifyHeader checks whether a header conforms to the consensus rules.
func (c *Clique) VerifyHeader(chain consensus.ChainHeaderReader, header *types.Header) error {
	return c.verifyHeader(chain, header, nil)
}

// VerifyHeaders is similar to VerifyHeader, but verifies a batch of headers. The
// method returns a quit channel to abort the operations and a results channel to
// retrieve the async verifications (the order is that of the input slice).
func (c *Clique) VerifyHeaders(chain consensus.ChainHeaderReader, headers []*types.Header) (chan<- struct{}, <-chan error) {
	abort := make(chan struct{})
	results := make(chan error, len(headers))

	go func() {
		for i, header := range headers {
			err := c.verifyHeader(chain, header, headers[:i])

			select {
			case <-abort:
				return
			case results <- err:
			}
		}
	}()
	return abort, results
}

// verifyHeader checks whether a header conforms to the consensus rules.The
// caller may optionally pass in a batch of parents (ascending order) to avoid
// looking those up from the database. This is useful for concurrently verifying
// a batch of new headers.
func (c *Clique) verifyHeader(chain consensus.ChainHeaderReader, header *types.Header, parents []*types.Header) error {
	if header.Number == nil {
		return errUnknownBlock
	}
	number := header.Number.Uint64()

	// Don't waste time checking blocks from the future
	if header.Time > uint64(time.Now().Unix()) {
		return consensus.ErrFutureBlock
	}
	// Checkpoint blocks need to enforce zero beneficiary.
	// Post-Erawan votes are carried in MixDigest, not Coinbase.
	checkpoint := isOnEpochStart(c.config, header.Number)
	if chain.Config().IsErawan(header.Number) {
		if checkpoint && getVoteAddr(chain.Config(), header) != (common.Address{}) {
			return errInvalidCheckpointBeneficiary
		}
	} else {
		if checkpoint && header.Coinbase != (common.Address{}) {
			return errInvalidCheckpointBeneficiary
		}
		// MixDigest must be zero pre-Erawan (no fork protection used).
		if header.MixDigest != (common.Hash{}) {
			return errInvalidMixDigest
		}
	}
	// Nonces must be 0x00..0 or 0xff..f, zeroes enforced on checkpoints
	if !bytes.Equal(header.Nonce[:], nonceAuthVote) && !bytes.Equal(header.Nonce[:], nonceDropVote) {
		return errInvalidVote
	}
	if checkpoint && !bytes.Equal(header.Nonce[:], nonceDropVote) {
		return errInvalidCheckpointVote
	}
	// Check that the extra-data contains both the vanity and signature
	if len(header.Extra) < extraVanity {
		return errMissingVanity
	}
	if len(header.Extra) < extraVanity+extraSeal {
		return errMissingSignature
	}
	// Ensure that the extra-data contains a signer list on checkpoint, but none otherwise.
	// For PoSA span boundaries, the extra data encodes validators + contract addresses.
	signersBytes := len(header.Extra) - extraVanity - extraSeal
	signerBytesLength := common.AddressLength
	if isNextBlockPoS(chain.Config(), header.Number) {
		checkpoint = needToUpdateValidatorList(chain.Config(), header.Number)
		if checkpoint {
			signerBytesLength = validatorBytesLength
			signersBytes -= contractBytesLength
		}
	}
	if c.config.IsBasel(header.Number) && header.Number.Cmp(new(big.Int).Add(c.config.BaselBlock.Block, common.Big1)) == 0 {
		// Exactly the contract addresses, unless also a span boundary.
		if !checkpoint && signersBytes != contractBytesLength {
			return errInvalidCheckpointSigners
		}
		checkpoint = true
	}
	if !checkpoint && signersBytes != 0 {
		return errExtraSigners
	}
	// A span boundary must carry at least the contract addresses. Without this
	// check a short body leaves signersBytes negative, and Go's -40%40 == 0
	// would let it pass the modulo check below.
	if checkpoint && (signersBytes < 0 || signersBytes%signerBytesLength != 0) {
		return errInvalidCheckpointSigners
	}
	// Ensure that the block doesn't contain any uncles which are meaningless in PoA
	if header.UncleHash != uncleHash {
		return errInvalidUncleHash
	}
	// Ensure that the block's difficulty is meaningful (may not be correct at this point).
	// Post-Chaophraya the seal verifier checks the difficulty; skip here.
	if number > 0 && !chain.Config().IsChaophraya(header.Number) {
		if header.Difficulty == nil || (header.Difficulty.Cmp(diffInTurn) != 0 && header.Difficulty.Cmp(diffNoTurn) != 0) {
			return errInvalidDifficulty
		}
	}
	// Verify that the gas limit is <= 2^63-1
	if header.GasLimit > params.MaxGasLimit {
		return fmt.Errorf("invalid gasLimit: have %v, max %v", header.GasLimit, params.MaxGasLimit)
	}
	// Validate post-merge header fields. Clique runs without a beacon consensus
	// layer, so every CL-sourced field must carry its deterministic empty value
	// once the corresponding fork is active, and be nil before it.
	config := chain.Config()
	if config.IsShanghai(header.Number, header.Time) {
		if header.WithdrawalsHash == nil {
			return errors.New("missing withdrawalsHash post-shanghai")
		}
		if *header.WithdrawalsHash != types.EmptyWithdrawalsHash {
			return fmt.Errorf("invalid withdrawalsHash: have %x, expected empty %x", *header.WithdrawalsHash, types.EmptyWithdrawalsHash)
		}
	} else if header.WithdrawalsHash != nil {
		return fmt.Errorf("invalid withdrawalsHash: have %x, expected nil pre-shanghai", *header.WithdrawalsHash)
	}
	if config.IsCancun(header.Number, header.Time) {
		if header.BlobGasUsed == nil {
			return errors.New("missing blobGasUsed post-cancun")
		}
		if *header.BlobGasUsed != 0 {
			return fmt.Errorf("invalid blobGasUsed: have %d, expected 0 on clique", *header.BlobGasUsed)
		}
		if header.ExcessBlobGas == nil {
			return errors.New("missing excessBlobGas post-cancun")
		}
		if *header.ExcessBlobGas != 0 {
			return fmt.Errorf("invalid excessBlobGas: have %d, expected 0 on clique", *header.ExcessBlobGas)
		}
		if header.ParentBeaconRoot == nil {
			return errors.New("missing parentBeaconRoot post-cancun")
		}
		if *header.ParentBeaconRoot != (common.Hash{}) {
			return fmt.Errorf("invalid parentBeaconRoot: have %#x, expected zero hash on clique", *header.ParentBeaconRoot)
		}
	} else {
		if header.BlobGasUsed != nil {
			return fmt.Errorf("invalid blobGasUsed: have %d, expected nil pre-cancun", *header.BlobGasUsed)
		}
		if header.ExcessBlobGas != nil {
			return fmt.Errorf("invalid excessBlobGas: have %d, expected nil pre-cancun", *header.ExcessBlobGas)
		}
		if header.ParentBeaconRoot != nil {
			return fmt.Errorf("invalid parentBeaconRoot: have %#x, expected nil pre-cancun", *header.ParentBeaconRoot)
		}
	}
	if config.IsPrague(header.Number, header.Time) {
		if header.RequestsHash == nil {
			return errors.New("missing requestsHash post-prague")
		}
		if *header.RequestsHash != types.EmptyRequestsHash {
			return fmt.Errorf("invalid requestsHash: have %x, expected empty %x on clique", *header.RequestsHash, types.EmptyRequestsHash)
		}
	} else if header.RequestsHash != nil {
		return fmt.Errorf("invalid requestsHash: have %x, expected nil pre-prague", *header.RequestsHash)
	}
	// Clique produces no block access list, and SlotNumber tracks beacon slots:
	// neither is ever populated on clique, and the seal hash covers neither.
	// This does not change with Amsterdam: nothing on the clique path computes
	// the values, so requiring the fields would accept any value in them.
	if header.BlockAccessListHash != nil {
		return fmt.Errorf("invalid blockAccessListHash: have %x, expected nil on clique", *header.BlockAccessListHash)
	}
	if header.SlotNumber != nil {
		return fmt.Errorf("invalid slotNumber: have %d, expected nil on clique", *header.SlotNumber)
	}
	// All basic checks passed, verify cascading fields
	return c.verifyCascadingFields(chain, header, parents)
}

// verifyCascadingFields verifies all the header fields that are not standalone,
// rather depend on a batch of previous headers. The caller may optionally pass
// in a batch of parents (ascending order) to avoid looking those up from the
// database. This is useful for concurrently verifying a batch of new headers.
func (c *Clique) verifyCascadingFields(chain consensus.ChainHeaderReader, header *types.Header, parents []*types.Header) error {
	// The genesis block is the always valid dead-end
	number := header.Number.Uint64()
	if number == 0 {
		return nil
	}
	// Ensure that the block's timestamp isn't too close to its parent
	var parent *types.Header
	if len(parents) > 0 {
		parent = parents[len(parents)-1]
	} else {
		parent = chain.GetHeader(header.ParentHash, number-1)
	}
	if parent == nil || parent.Number.Uint64() != number-1 || parent.Hash() != header.ParentHash {
		return consensus.ErrUnknownAncestor
	}
	if parent.Time+c.config.GetBlockPeriod(header.Number) > header.Time {
		return errInvalidTimestamp
	}
	// Verify that the gasUsed is <= gasLimit
	if header.GasUsed > header.GasLimit {
		return fmt.Errorf("invalid gasUsed: have %d, gasLimit %d", header.GasUsed, header.GasLimit)
	}
	// Retrieve the snapshot needed to verify this header and cache it
	snap, err := c.snapshot(chain, number-1, header.ParentHash, parents)
	if err != nil {
		return err
	}
	if !chain.Config().IsLondon(header.Number) {
		// Verify BaseFee not present before EIP-1559 fork.
		if header.BaseFee != nil {
			return fmt.Errorf("invalid baseFee before fork: have %d, want <nil>", header.BaseFee)
		}
		if err := misc.VerifyGaslimit(parent.GasLimit, header.GasLimit); err != nil {
			return err
		}
	} else {
		// Verify the header's EIP-1559 attributes using the KIP-1559 parameters
		// the producer put in the extra-data vanity (see Prepare): base fee floor
		// [0:16], elasticity multiplier [16:24], base fee change denominator [24:32].
		if len(header.Extra) < extraVanity {
			return errMissingVanity
		}
		eip1559Cfg := eip1559.HeaderParams(chain.Config(), header)
		if err := eip1559.VerifyEIP1559HeaderWithParams(chain.Config(), eip1559Cfg, parent, header); err != nil {
			return err
		}
	}
	// The block after Basel names the super node the snapshot adopts: it has to
	// be the one Basel registered, next to the parent's contract addresses.
	if c.config.IsBasel(header.Number) && header.Number.Cmp(new(big.Int).Add(c.config.BaselBlock.Block, common.Big1)) == 0 && !isSpanBoundary(chain.Config(), header.Number) {
		want := append(append(snap.SystemContracts.StakeManager.Bytes(), snap.SystemContracts.SlashManager.Bytes()...), c.config.BaselBlock.SuperNode.Bytes()...)
		if !bytes.Equal(header.Extra[extraVanity:len(header.Extra)-extraSeal], want) {
			return errInvalidCheckpointSigners
		}
	}
	// Pre-Chaophraya: If the block is a checkpoint block, verify the signer list
	if !chain.Config().IsChaophraya(header.Number) && isOnEpochStart(c.config, header.Number) {
		signers := make([]byte, len(snap.Signers)*common.AddressLength)
		for i, val := range snap.signers() {
			copy(signers[i*common.AddressLength:], val[:])
		}
		extraSuffix := len(header.Extra) - extraSeal
		if !c.config.IsChaophraya(header.Number) {
			if !bytes.Equal(header.Extra[extraVanity:extraSuffix], signers) {
				return errMismatchingCheckpointSigners
			}
		}
	}
	// All basic checks passed, verify the seal and return
	if chain.Config().IsChaophraya(header.Number) {
		return c.verifySealPoS(snap, header, parents)
	}
	return c.verifySeal(snap, header, parents)
}

// snapshot retrieves the authorization snapshot at a given point in time.
func (c *Clique) snapshot(chain consensus.ChainHeaderReader, number uint64, hash common.Hash, parents []*types.Header) (*Snapshot, error) {
	// Search for a snapshot in memory or on disk for checkpoints
	var (
		headers []*types.Header
		snap    *Snapshot
	)
	for snap == nil {
		// If an in-memory snapshot was found, use that
		if s, ok := c.recents.Get(hash); ok {
			snap = s
			break
		}
		// If an on-disk checkpoint snapshot can be found, use that
		if number%checkpointInterval == 0 {
			if s, err := loadSnapshot(c.config, c.signatures, c.db, hash); err == nil {
				log.Trace("Loaded voting snapshot from disk", "number", number, "hash", hash)
				snap = s
				break
			}
		}
		// If we're at the genesis, snapshot the initial state. Alternatively if we're
		// at a checkpoint block without a parent (light client CHT), or we have piled
		// up more headers than allowed to be reorged (chain reinit from a freezer),
		// consider the checkpoint trusted and snapshot it.
		if number == 0 || (isOnEpochStart(c.config, new(big.Int).SetUint64(number)) && (len(headers) > params.FullImmutabilityThreshold || chain.GetHeaderByNumber(number-1) == nil)) {
			checkpoint := chain.GetHeaderByNumber(number)
			if checkpoint != nil {
				hash := checkpoint.Hash()

				// PoSA (post-Chaophraya): the validator set + system contracts for the
				// span starting at `number` are committed in the PREVIOUS block's
				// extra-data (the span-commitment block), not in this block as a legacy
				// signer list, laid out the same way apply() reads at span boundaries:
				//
				//	extra = vanity || <validators(40B each)> || <3 contract addrs (60B)> || seal
				//
				// A snap-synced node never built the snapshot incrementally, so seed it
				// from that span-commitment block; otherwise the legacy parse below
				// treats the whole blob as 20-byte signers, yielding a garbage validator
				// set that makes apply() reject the next block as "unauthorized signer".
				if number > 0 && c.config.IsChaophraya(checkpoint.Number) {
					if commit := chain.GetHeaderByNumber(number - 1); commit != nil {
						validatorBytes, contracts, err := parseSpanExtra(c.config, number, commit.Extra)
						if err == nil {
							var validators []common.Address
							if validators, err = utils.ParseValidators(validatorBytes); err == nil && len(validators) == 0 {
								err = fmt.Errorf("span-commitment block %d carries no validators", commit.Number)
							}
							if err == nil {
								s := newSnapshot(c.config, c.signatures, number, hash, validators)
								s.Validators = validators
								s.SystemContracts = contracts
								if err := s.store(c.db); err != nil {
									return nil, err
								}
								snap = s
								log.Info("Stored PoSA checkpoint snapshot to disk", "number", number, "hash", hash, "validators", len(s.Validators))
								break
							}
						}
						if err != nil {
							log.Warn("Failed to seed PoSA snapshot, falling back to legacy parse", "number", number, "err", err)
						}
					}
				}

				signers := make([]common.Address, (len(checkpoint.Extra)-extraVanity-extraSeal)/common.AddressLength)
				for i := 0; i < len(signers); i++ {
					copy(signers[i][:], checkpoint.Extra[extraVanity+i*common.AddressLength:])
				}
				snap = newSnapshot(c.config, c.signatures, number, hash, signers)
				if err := snap.store(c.db); err != nil {
					return nil, err
				}
				log.Info("Stored checkpoint snapshot to disk", "number", number, "hash", hash)
				break
			}
		}
		// No snapshot for this header, gather the header and move backward
		var header *types.Header
		if len(parents) > 0 {
			// If we have explicit parents, pick from there (enforced)
			header = parents[len(parents)-1]
			if header.Hash() != hash || header.Number.Uint64() != number {
				return nil, consensus.ErrUnknownAncestor
			}
			parents = parents[:len(parents)-1]
		} else {
			// No explicit parents (or no more left), reach out to the database
			header = chain.GetHeader(hash, number)
			if header == nil {
				return nil, consensus.ErrUnknownAncestor
			}
		}
		headers = append(headers, header)
		number, hash = number-1, header.ParentHash
	}

	// Previous snapshot found, apply any pending headers on top of it
	for i := 0; i < len(headers)/2; i++ {
		headers[i], headers[len(headers)-1-i] = headers[len(headers)-1-i], headers[i]
	}
	snap, err := snap.apply(chain.Config(), headers)
	if err != nil {
		return nil, err
	}
	c.recents.Add(snap.Hash, snap)

	// If we've generated a new checkpoint snapshot, save to disk.
	// Also save at the Chaophraya activation block so PoSA resumes cleanly.
	chaophrayaBlock := chain.Config().ChaophrayaBlock
	if (snap.Number%checkpointInterval == 0 || (chaophrayaBlock != nil && snap.Number == chaophrayaBlock.Uint64())) && len(headers) > 0 {
		if err = snap.store(c.db); err != nil {
			return nil, err
		}
		log.Trace("Stored voting snapshot to disk", "number", snap.Number, "hash", snap.Hash)
	}

	return snap, err
}

// VerifyUncles implements consensus.Engine, always returning an error for any
// uncles as this consensus mechanism doesn't permit uncles.
func (c *Clique) VerifyUncles(chain consensus.ChainReader, block *types.Block) error {
	if len(block.Uncles()) > 0 {
		return errors.New("uncles not allowed")
	}
	return nil
}

func (c *Clique) verifySeal(snap *Snapshot, header *types.Header, parents []*types.Header) error {
	// Verifying the genesis block is not supported
	number := header.Number.Uint64()
	if number == 0 {
		return errUnknownBlock
	}
	// Resolve the authorization key and check against signers
	signer, err := ecrecover(header, c.signatures)
	if err != nil {
		return err
	}
	if _, ok := snap.Signers[signer]; !ok {
		return errUnauthorizedSigner
	}
	for seen, recent := range snap.Recents {
		if recent == signer {
			// Signer is among recents, only fail if the current block doesn't shift it out
			if limit := uint64(len(snap.Signers)/2 + 1); seen > number-limit {
				return errRecentlySigned
			}
		}
	}
	// Ensure that the difficulty corresponds to the turn-ness of the signer
	if !c.fakeDiff {
		inturn := snap.inturn(header.Number.Uint64(), signer)
		if inturn && header.Difficulty.Cmp(diffInTurn) != 0 {
			return errWrongDifficulty
		}
		if !inturn && header.Difficulty.Cmp(diffNoTurn) != 0 {
			return errWrongDifficulty
		}
	}
	return nil
}

// verifySealPoS checks the seal for a Chaophraya (PoSA) block.
func (c *Clique) verifySealPoS(snap *Snapshot, header *types.Header, parents []*types.Header) error {
	number := header.Number.Uint64()
	if number == 0 {
		return errUnknownBlock
	}
	// Resolve the authorization key and check against validators/official-node/super-node
	signer, err := ecrecover(header, c.signatures)
	if err != nil {
		return err
	}
	// Work on a copy: snap is the parent's cached snapshot.
	if c.config.IsBasel(header.Number) && header.Number.Cmp(new(big.Int).Add(c.config.BaselBlock.Block, common.Big1)) == 0 {
		cpy := *snap
		cpy.SystemContracts.OfficialNode = common.Address{}
		cpy.SystemContracts.SuperNode = c.config.BaselBlock.SuperNode
		snap = &cpy
	}
	if _, ok := snap.Signers[signer]; !ok &&
		signer != snap.SystemContracts.OfficialNode &&
		signer != snap.SystemContracts.SuperNode {
		return errUnauthorizedSigner
	}
	// Only OfficialNode/SuperNode may produce out-of-turn blocks
	if isNoturnDifficulty(header.Difficulty) && signer != snap.SystemContracts.OfficialNode && signer != snap.SystemContracts.SuperNode {
		return errInvalidDifficulty
	}
	// From Zurich the coinbase is the signer. The block's fees are paid out from
	// the coinbase by the distributeReward system transaction, so the sealer must
	// not be able to name another account there. Before Zurich only out-of-turn
	// blocks had their coinbase checked.
	if c.config.IsZurich(header.Number) {
		if header.Coinbase != signer {
			return errCoinbaseNotSigner
		}
	} else if !isInturnDifficulty(header.Difficulty) && header.Coinbase != snap.SystemContracts.OfficialNode && header.Coinbase != snap.SystemContracts.SuperNode {
		return errUnauthorizedSigner
	}
	// Ensure that the difficulty corresponds to the turn-ness of the signer
	if !c.fakeDiff {
		inturn := snap.inturn(number, signer)
		if inturn && !isInturnDifficulty(header.Difficulty) {
			return errWrongDifficulty
		}
		if !inturn && !isNoturnDifficulty(header.Difficulty) {
			return errWrongDifficulty
		}
	}
	return nil
}

// Prepare implements consensus.Engine, preparing all the consensus fields of the
// header for running the transactions on top.
func (c *Clique) Prepare(chain consensus.ChainHeaderReader, header *types.Header) error {
	number := header.Number.Uint64()
	// Pre-Erawan: zero the Coinbase so a vote can be placed there.
	// Post-Erawan: leave Coinbase as-is (it carries the fee recipient); votes go into MixDigest.
	// Post-Chaophraya: Coinbase is the validator/signer address.
	if !chain.Config().IsErawan(header.Number) {
		header.Coinbase = common.Address{}
	}
	if chain.Config().IsChaophraya(header.Number) {
		c.lock.RLock()
		header.Coinbase = c.val
		c.lock.RUnlock()
	}
	header.Nonce = types.BlockNonce{}

	// Assemble the voting snapshot to check which votes make sense
	snap, err := c.snapshot(chain, number-1, header.ParentHash, nil)
	if err != nil {
		return err
	}

	c.lock.RLock()
	if !isOnEpochStart(c.config, header.Number) {
		// Gather all the proposals that make sense voting on
		addresses := make([]common.Address, 0, len(c.proposals))
		for address, authorize := range c.proposals {
			if snap.validVote(address, authorize) {
				addresses = append(addresses, address)
			}
		}
		// If there's pending proposals, cast a vote on them.
		// Post-Erawan: encode the vote address in MixDigest (Coinbase is the fee recipient).
		// Pre-Erawan: encode the vote address in Coinbase.
		if len(addresses) > 0 {
			addr := addresses[rand.Intn(len(addresses))]
			if chain.Config().IsErawan(header.Number) {
				header.MixDigest = common.BytesToHash(addr.Bytes())
			} else {
				header.Coinbase = addr
			}
			if c.proposals[addr] {
				copy(header.Nonce[:], nonceAuthVote)
			} else {
				copy(header.Nonce[:], nonceDropVote)
			}
		}
	}
	c.lock.RUnlock()

	// Copy signer protected by mutex to avoid race condition
	c.lock.RLock()
	signer := c.val
	c.lock.RUnlock()

	// Set the correct difficulty
	header.Difficulty = calcDifficulty(snap, signer)

	// Ensure the extra data has all its components
	if len(header.Extra) < extraVanity {
		header.Extra = append(header.Extra, bytes.Repeat([]byte{0x00}, extraVanity-len(header.Extra))...)
	}
	header.Extra = header.Extra[:extraVanity]

	// From London on, the vanity carries the KIP-1559 parameters the block is
	// priced with, which verifyCascadingFields checks the base fee against.
	if chain.Config().IsLondon(header.Number) {
		parent := chain.GetHeader(header.ParentHash, number-1)
		if parent == nil {
			return consensus.ErrUnknownAncestor
		}
		vanity, err := c.eip1559Vanity(chain, parent)
		if err != nil {
			return err
		}
		copy(header.Extra, vanity)
	}

	// On epoch boundaries (pre-Chaophraya), embed the signer list.
	if isOnEpochStart(c.config, header.Number) && !chain.Config().IsChaophraya(header.Number) {
		for _, s := range snap.signers() {
			header.Extra = append(header.Extra, s[:]...)
		}
	}

	// At PoSA span boundaries, embed the validator list + contract addresses.
	if isSpanBoundary(chain.Config(), header.Number) {
		spanBytes, err := c.spanExtra(header)
		if err != nil {
			log.Error("GetCurrentValidators", "err", err.Error())
			return errors.New("unknown validators")
		}
		header.Extra = append(header.Extra, spanBytes...)
	}

	// Ensure the timestamp has the correct delay
	parent := chain.GetHeader(header.ParentHash, number-1)
	if parent == nil {
		return consensus.ErrUnknownAncestor
	}

	if c.config.IsBasel(header.Number) && header.Number.Cmp(new(big.Int).Add(c.config.BaselBlock.Block, common.Big1)) == 0 {
		var systemContracts *ctypes.SystemContracts
		_, systemContracts, err = c.contractClient.GetCurrentValidatorsWithSuperNode(c.getValidatorContract(header), header.ParentHash, new(big.Int).SetUint64(number+1))
		if err != nil {
			log.Error("GetCurrentValidatorsWithSuperNode (Basel activation)", "err", err)
			return errors.New("unknown validators")
		}
		header.Extra = append(header.Extra, systemContracts.StakeManager.Bytes()...)
		header.Extra = append(header.Extra, systemContracts.SlashManager.Bytes()...)
		header.Extra = append(header.Extra, systemContracts.SuperNode.Bytes()...)
	}

	header.Extra = append(header.Extra, make([]byte, extraSeal)...)

	// Pre-Erawan: MixDigest is reserved and must be zero.
	// Post-Erawan: MixDigest may carry a vote address; don't clear it here.
	if !chain.Config().IsErawan(header.Number) {
		header.MixDigest = common.Hash{}
	}

	period := c.config.GetBlockPeriod(header.Number)
	header.Time = parent.Time + period

	if wasSlashed, err := c.isPreviousBlockSlashed(chain, snap, parent, header); err == nil && wasSlashed {
		// The penalty is an absolute 2s at every block period.
		header.Time += 2
	}

	if header.Time < uint64(time.Now().Unix()) {
		header.Time = uint64(time.Now().Unix())
	}

	// Populate post-merge header fields with deterministic empty values. Clique runs
	// without a beacon CL, so these fields exist only to keep RLP/seal-hash format
	// compatible with the post-merge header layout. verifyHeader enforces these values.
	cfg := chain.Config()
	if cfg.IsShanghai(header.Number, header.Time) {
		empty := types.EmptyWithdrawalsHash
		header.WithdrawalsHash = &empty
	}
	if cfg.IsCancun(header.Number, header.Time) {
		header.BlobGasUsed = new(uint64)
		header.ExcessBlobGas = new(uint64)
		var zero common.Hash
		header.ParentBeaconRoot = &zero
	}
	if cfg.IsPrague(header.Number, header.Time) {
		empty := types.EmptyRequestsHash
		header.RequestsHash = &empty
	}
	return nil
}

// isPreviousBlockSlashed returns true when the previous block was signed out-of-turn
// by the super-node and the in-turn signer for that block has not been slashed yet.
func (c *Clique) isPreviousBlockSlashed(chain consensus.ChainHeaderReader, snap *Snapshot, parent *types.Header, header *types.Header) (bool, error) {
	if c.contractClient == nil {
		return false, nil
	}
	if !c.config.IsBasel(parent.Number) {
		return false, nil
	}
	// Before Zurich the first block of a span never carries the penalty, so a
	// super-node block at the span end is followed within milliseconds instead
	// of the 2s every other backup block buys. Kept as is before Zurich so a
	// pre-Zurich sealer stamps exactly what v2.4.0 stamps; from Zurich the span
	// boundary is penalised like any other height.
	spanFirst := isSpanFirstBlock(c.config, header.Number)
	if spanFirst && !c.config.IsZurich(header.Number) {
		return false, nil
	}
	if parent.Coinbase != snap.SystemContracts.SuperNode || !isNoturnDifficulty(parent.Difficulty) {
		return false, nil
	}
	// snap is the snapshot at the parent. At a span boundary it already holds
	// the next span's validator set, so the parent's in-turn signer has to be
	// read from the snapshot before it.
	inturnSnap := snap
	if spanFirst {
		var err error
		if inturnSnap, err = c.snapshot(chain, parent.Number.Uint64()-1, parent.ParentHash, nil); err != nil {
			return false, err
		}
	}
	previousInturnSigner := inturnSnap.getInturnSigner(header.Number.Uint64() - 1)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	currentSpan, err := c.contractClient.GetCurrentSpan(ctx, header, c.getValidatorContract(header))
	if err != nil {
		return false, err
	}
	slashed, err := c.contractClient.IsSlashed(snap.SystemContracts.SlashManager, chain, previousInturnSigner, currentSpan, parent)
	if err != nil {
		return false, err
	}
	log.Debug("Checked previous block slash status", "previousInturnSigner", previousInturnSigner, "alreadySlashed", slashed, "parent", parent.Number)
	return !slashed, nil
}

// Finalize implements consensus.Engine.
// For Chaophraya blocks it replays the pre-identified system transactions
// (commitSpan, slash, distributeIncoming) that were skipped by the state
// processor. receipts and usedGas are in/out: the caller passes user-tx totals
// and this method appends system-tx receipts and accumulates their gas so the
// caller can build a correct ProcessResult.
//
// Every system transaction the block owes has to be in its body, and every
// system transaction in its body has to be owed: either way round the block is
// invalid. A missing one would otherwise be passed over -- the proposer could
// leave out distributeIncoming after the fee pot has already been moved to the
// coinbase, and keep the delegators' share and the burn.
func (c *Clique) Finalize(chain consensus.ChainHeaderReader, header *types.Header, st vm.StateDB, body *types.Body, receipts *types.Receipts, usedGas *uint64) error {
	if !chain.Config().IsChaophraya(header.Number) || c.contractClient == nil {
		return nil
	}

	validatorContract := c.getValidatorContract(header)
	snap, err := c.snapshot(chain, header.Number.Uint64()-1, header.ParentHash, nil)
	if err != nil {
		return fmt.Errorf("finalize: snapshot: %w", err)
	}

	// The same view of the parent's snapshot FinalizeAndAssemble had.
	if c.config.IsBasel(header.Number) && header.Number.Cmp(new(big.Int).Add(c.config.BaselBlock.Block, big.NewInt(1))) == 0 {
		cpy := *snap
		cpy.SystemContracts.OfficialNode = common.Address{}
		cpy.SystemContracts.SuperNode = c.config.BaselBlock.SuperNode
		snap = &cpy
	}

	statedb, ok := st.(*state.StateDB)
	if !ok {
		return fmt.Errorf("finalize: state is %T, not *state.StateDB", st)
	}

	if c.config.IsLausanne(header.Number) && header.Number.Cmp(c.config.LausanneBlock) == 0 {
		if err := c.applyLausanneHardfork(header, statedb, snap.SystemContracts.StakeManager, snap.SystemContracts.SlashManager); err != nil {
			return fmt.Errorf("finalize: lausanne hard fork: %w", err)
		}
	}

	if chain.Config().ChaophrayaBlock.Cmp(header.Number) == 0 {
		log.Info("⭐️ POS Started", "number", header.Number, "validatorContract", validatorContract)
	}

	cx := chainContext{ChainHeaderReader: chain, clique: c}

	parent := chain.GetHeader(header.ParentHash, header.Number.Uint64()-1)
	if parent == nil {
		return consensus.ErrUnknownAncestor
	}
	upgradeCtx, err := c.zurichUpgradeContext(chain, header, parent, snap)
	if err != nil {
		return fmt.Errorf("finalize: %w", err)
	}
	systemcontracts.ApplyUpgrades(c.config, header.Number, parent.Time, header.Time, statedb, false, upgradeCtx)

	txs := make([]*types.Transaction, 0)
	var sysReceipts []*types.Receipt

	// Collect system txs that were skipped by Process.
	systemTxs := make([]*types.Transaction, 0, len(body.Transactions))
	for _, tx := range body.Transactions {
		if isSystem, _ := c.IsSystemTransaction(tx, header, chain); isSystem {
			systemTxs = append(systemTxs, tx)
		} else if c.IsCoinbaseSystemCall(tx, header, chain) {
			return fmt.Errorf("%w: %v", errCoinbaseSystemCall, tx.Hash())
		}
	}
	// No transaction above set a delegation, so one found now was there before
	// the block.
	if c.config.IsZurich(header.Number) && statedb.GetCodeSize(header.Coinbase) != 0 {
		return fmt.Errorf("%w: %v", errCoinbaseDelegated, header.Coinbase)
	}

	// When called from state_processor.Process, usedGas is non-nil and we must
	// accumulate system-tx gas. Use header.GasUsed as a scratch variable otherwise.
	gasPtr := usedGas
	if gasPtr == nil {
		scratch := header.GasUsed
		gasPtr = &scratch
	}

	if c.config.IsBasel(header.Number) && header.Number.Cmp(c.config.BaselBlock.Block) == 0 {
		validatorId, superNodeAddress, err := c.applyBaselHardfork(header, statedb, snap.SystemContracts.StakeManager, snap.SystemContracts.SlashManager)
		if err != nil {
			return fmt.Errorf("finalize: basel hard fork: %w", err)
		}
		if err := c.initialSuperNode(validatorId, superNodeAddress, statedb, header, cx, &txs, &sysReceipts, &systemTxs, gasPtr, false, snap); err != nil {
			return fmt.Errorf("finalize: initialSuperNode: %w", err)
		}
	}

	if c.config.IsOnZurich(header.Number, parent.Time, header.Time) {
		if err := c.initializeZurichContract(statedb, header, cx, &txs, &sysReceipts, &systemTxs, gasPtr, false, snap); err != nil {
			return fmt.Errorf("finalize: initializeZurichContract: %w", err)
		}
	}

	if isSpanCommitmentBlock(chain.Config(), header.Number) {
		if err := c.commitSpan(c.val, statedb, header, cx, &txs, &sysReceipts, &systemTxs, gasPtr, false); err != nil {
			return fmt.Errorf("%w: %w", errInvalidSpan, err)
		}
	}

	blockSigner, _ := ecrecover(header, c.signatures)
	if !isInturnDifficulty(header.Difficulty) && (blockSigner == snap.SystemContracts.OfficialNode || blockSigner == snap.SystemContracts.SuperNode) {
		inturnSigner := snap.getInturnSigner(header.Number.Uint64())
		if err := c.slash(inturnSigner, chain, statedb, header, cx, &txs, &sysReceipts, &systemTxs, gasPtr, false, snap); err != nil {
			return fmt.Errorf("finalize: slash: %w", err)
		}
	}

	if err := c.distributeIncoming(header.Coinbase, statedb, header, cx, &txs, &sysReceipts, &systemTxs, gasPtr, false, snap); err != nil {
		return fmt.Errorf("finalize: distributeIncoming: %w", err)
	}

	// Each system tx above consumed its own from the front of systemTxs. One
	// left over is one the block was not owed, and it would sit in the body
	// with no receipt.
	if len(systemTxs) > 0 {
		return fmt.Errorf("%w: %d left over, first %v", errUnexpectedSystemTx, len(systemTxs), systemTxs[0].Hash())
	}

	if receipts != nil {
		*receipts = append(*receipts, sysReceipts...)
	}
	return nil
}

// FinalizeAndAssemble implements consensus.Engine, ensuring no uncles are set,
// nor block rewards given, and returns the final block.
//
// The returned receipts are not the ones passed in: post-Chaophraya this appends
// system transactions of its own, and their receipts are part of the block's
// ReceiptHash. The caller has to persist what comes back, or a node that mines
// such a block would store fewer receipts than the block claims to have.
func (c *Clique) FinalizeAndAssemble(ctx context.Context, chain consensus.ChainHeaderReader, header *types.Header, statedb *state.StateDB, body *types.Body, receipts []*types.Receipt) (*types.Block, []*types.Receipt, error) {
	// Empty withdrawals (nil or zero-length slice) are accepted post-Shanghai so the
	// header's WithdrawalsHash can be set to EmptyWithdrawalsHash. Non-empty lists are
	// rejected because clique has no beacon CL to source validator withdrawals from.
	if len(body.Withdrawals) > 0 {
		return nil, nil, errors.New("clique does not support non-empty withdrawals")
	}

	snap, err := c.snapshot(chain, header.Number.Uint64()-1, header.ParentHash, nil)
	if err != nil {
		return nil, nil, err
	}

	if c.config.IsLausanne(header.Number) && header.Number.Cmp(c.config.LausanneBlock) == 0 {
		err := c.applyLausanneHardfork(header, statedb, snap.SystemContracts.StakeManager, snap.SystemContracts.SlashManager)
		if err != nil {
			return nil, nil, err
		}
	}

	parent := chain.GetHeader(header.ParentHash, header.Number.Uint64()-1)
	if parent == nil {
		return nil, nil, errors.New("parent not found")
	}
	// Gated exactly as Finalize gates itself. Finalize returns at the top when the
	// chain is pre-Chaophraya or no contract client has been injected yet, so
	// applying the upgrade here unconditionally would have the miner install the
	// V4 bytecode on a block every importing node leaves alone -- the sealed block
	// would then be rejected network-wide as an invalid merkle root. It also keeps
	// zurichUpgradeContext away from a nil contract client, which Finalize is
	// already protected from.
	if chain.Config().IsChaophraya(header.Number) && c.contractClient != nil {
		if c.config.IsZurich(header.Number) && statedb.GetCodeSize(header.Coinbase) != 0 {
			return nil, nil, fmt.Errorf("%w: %v", errCoinbaseDelegated, header.Coinbase)
		}
		upgradeCtx, err := c.zurichUpgradeContext(chain, header, parent, snap)
		if err != nil {
			return nil, nil, err
		}
		systemcontracts.ApplyUpgrades(c.config, header.Number, parent.Time, header.Time, statedb, false, upgradeCtx)
	}

	txs := body.Transactions

	if chain.Config().IsChaophraya(header.Number) {

		cx := chainContext{ChainHeaderReader: chain, clique: c}

		newTxs := make([]*types.Transaction, 0)
		newReceipts := make([]*types.Receipt, 0)

		if c.config.IsBasel(header.Number) && header.Number.Cmp(c.config.BaselBlock.Block) == 0 {
			validatorId, superNodeAddress, err := c.applyBaselHardfork(header, statedb, snap.SystemContracts.StakeManager, snap.SystemContracts.SlashManager)
			if err != nil {
				return nil, nil, err
			}
			if err := c.initialSuperNode(validatorId, superNodeAddress, statedb, header, cx, &newTxs, &newReceipts, nil, &header.GasUsed, true, snap); err != nil {
				return nil, nil, err
			}
		}

		if c.config.IsBasel(header.Number) && header.Number.Cmp(new(big.Int).Add(c.config.BaselBlock.Block, big.NewInt(1))) == 0 {
			cpy := *snap
			cpy.SystemContracts.OfficialNode = common.Address{}
			cpy.SystemContracts.SuperNode = c.config.BaselBlock.SuperNode
			snap = &cpy
		}

		if c.config.IsOnZurich(header.Number, parent.Time, header.Time) {
			if err := c.initializeZurichContract(statedb, header, cx, &newTxs, &newReceipts, nil, &header.GasUsed, true, snap); err != nil {
				return nil, nil, err
			}
		}

		if isSpanCommitmentBlock(chain.Config(), header.Number) {
			if err := c.commitSpan(c.val, statedb, header, cx, &newTxs, &newReceipts, nil, &header.GasUsed, true); err != nil {
				return nil, nil, errInvalidSpan
			}
		}

		if !isInturnDifficulty(header.Difficulty) && (header.Coinbase == snap.SystemContracts.OfficialNode || header.Coinbase == snap.SystemContracts.SuperNode) {
			inturnSigner := snap.getInturnSigner(header.Number.Uint64())
			log.Debug("🗡️  Slashing validator (FinalizeAndAssemble)", "signer", inturnSigner, "number", header.Number)
			if err := c.slash(inturnSigner, chain, statedb, header, cx, &newTxs, &newReceipts, nil, &header.GasUsed, true, snap); err != nil {
				return nil, nil, err
			}
		}

		if err := c.distributeIncoming(c.val, statedb, header, cx, &newTxs, &newReceipts, nil, &header.GasUsed, true, snap); err != nil {
			return nil, nil, err
		}

		txs = append(txs, newTxs...)
		receipts = append(receipts, newReceipts...)
	}

	// Assign the final state root to header.
	header.Root = statedb.IntermediateRoot(chain.Config().IsEIP158(header.Number))
	header.UncleHash = types.CalcUncleHash(nil)

	// Assemble and return the final block for sealing.
	// Post-Shanghai: pass an empty non-nil Withdrawals slice so that types.NewBlock
	// sets header.WithdrawalsHash = EmptyWithdrawalsHash instead of nil.
	// Passing nil would make NewBlock overwrite the hash we set in Prepare to nil,
	// causing verifyHeader to reject the block with "missing withdrawalsHash".
	var withdrawals types.Withdrawals
	if chain.Config().IsShanghai(header.Number, header.Time) {
		withdrawals = types.Withdrawals{}
	}
	return types.NewBlock(header, &types.Body{Transactions: txs, Withdrawals: withdrawals}, receipts, trie.NewStackTrie(nil)), receipts, nil
}

// Authorize injects a private key into the consensus engine to mint new blocks
// with.
func (c *Clique) Authorize(signer common.Address, signFn SignerFn, signTxFn ctypes.SignerTxFn) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.val = signer
	c.signFn = signFn
	c.signTxFn = signTxFn
	if c.contractClient != nil {
		c.contractClient.Inject(signer, signTxFn)
	}
}

func (c *Clique) applyLausanneHardfork(header *types.Header, state *state.StateDB, stakeManager common.Address, slashManager common.Address) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stakeManagerStorage, err := c.contractClient.GetStakeManagerStorage(ctx, header, c.getValidatorContract(header))
	if err != nil {
		return fmt.Errorf("failed to get stake manager storage: %v", err)
	}
	stakeManagerVault, err := c.contractClient.GetStakeManagerVault(ctx, header, stakeManager)
	if err != nil {
		return fmt.Errorf("failed to get stake manager vault: %v", err)
	}
	nftContract, err := c.contractClient.GetNftContract(ctx, header, stakeManager)
	if err != nil {
		return fmt.Errorf("failed to get nft contract: %v", err)
	}
	kkub, err := c.contractClient.GetKKUB(ctx, header, stakeManager)
	if err != nil {
		return fmt.Errorf("failed to get kkub: %v", err)
	}
	slashThreshold, err := c.contractClient.GetSlashThreshold(ctx, header, slashManager)
	if err != nil {
		return fmt.Errorf("failed to get slash threshold: %v", err)
	}
	slashEpochSize, err := c.contractClient.GetSlashEpochSize(ctx, header, slashManager)
	if err != nil {
		return fmt.Errorf("failed to get slash epoch size: %v", err)
	}
	soloSlashRate, err := c.contractClient.GetSoloSlashRate(ctx, header, stakeManagerStorage)
	if err != nil {
		return fmt.Errorf("failed to get solo slash rate: %v", err)
	}
	params := lausanne.LausanneParams{
		StakeManagerV2:        stakeManager,
		StakeManagerStorageV2: stakeManagerStorage,
		StakeManagerVault:     stakeManagerVault,
		SlashManagerV2:        slashManager,
		NftContract:           nftContract,
		KKub:                  kkub,
		SlashThreshold:        slashThreshold,
		SlashEpochSize:        slashEpochSize,
		SoloSlashRate:         soloSlashRate,
	}

	instruction, err := lausanne.New(params)
	if err != nil {
		return fmt.Errorf("failed to create lausanne instruction: %v", err)
	}
	hardfork.ApplyHardfork(state, instruction)
	log.Info("⭐️ Lausanne Started", "number", header.Number, "name", instruction.Name, "stakeManagerStorage", stakeManagerStorage, "stakeManager", stakeManager, "slashManager", slashManager, "nftContract", nftContract, "kkub", kkub, "slashThreshold", slashThreshold, "slashEpochSize", slashEpochSize, "soloSlashRate", soloSlashRate)
	return nil
}

func (c *Clique) applyBaselHardfork(header *types.Header, state *state.StateDB, stakeManager common.Address, slashManager common.Address) (uint64, common.Address, error) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stakeManagerStorage, err := c.contractClient.GetStakeManagerStorage(ctx, header, c.getValidatorContract(header))
	if err != nil {
		return 0, common.Address{}, fmt.Errorf("failed to get stake manager storage: %v", err)
	}
	stakeManagerVault, err := c.contractClient.GetStakeManagerVault(ctx, header, stakeManager)
	if err != nil {
		return 0, common.Address{}, fmt.Errorf("failed to get stake manager vault: %v", err)
	}
	nftContract, err := c.contractClient.GetNftContract(ctx, header, stakeManager)
	if err != nil {
		return 0, common.Address{}, fmt.Errorf("failed to get nft contract: %v", err)
	}
	bkcValidatorSet := c.getValidatorContract(header)

	officialNodeValidatorShare, err := c.contractClient.GetValidatorInfoValidatorShareContractByIndex(ctx, header, stakeManagerStorage, big.NewInt(0))
	if err != nil {
		return 0, common.Address{}, fmt.Errorf("failed to get official node validator share: %v", err)
	}
	params := basel.BaselParams{
		StakeManagerV3:             stakeManager,
		StakeManagerStorageV3:      stakeManagerStorage,
		StakeManagerVaultV3:        stakeManagerVault,
		SlashManagerV3:             slashManager,
		NftContractV3:              nftContract,
		BKCValidatorSetV3:          bkcValidatorSet,
		OfficialNodeValidatorShare: officialNodeValidatorShare,
		SuperNodeAddress:           c.config.BaselBlock.SuperNode,
		SuperNodeOwnerAddress:      c.config.BaselBlock.SuperNodeOwner,
		BaselBlock:                 c.config.BaselBlock.Block,
	}

	instruction, nextValidatorId, superNodeAddress, err := basel.New(state, params)
	if err != nil {
		return 0, common.Address{}, fmt.Errorf("failed to create basel instruction: %v", err)
	}
	hardfork.ApplyHardfork(state, instruction)
	log.Info("⭐️ Basel Started", "number", header.Number, "name", instruction.Name, "nextValidatorId", nextValidatorId, "superNodeAddress", superNodeAddress)
	return nextValidatorId, superNodeAddress, nil
}

func (c *Clique) initialSuperNode(validatorId uint64, superNodeAddress common.Address, state *state.StateDB, header *types.Header, chain ctypes.ChainContext,
	txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool, snap *Snapshot) error {
	return c.contractClient.InitialSuperNode(snap.SystemContracts.StakeManager, validatorId, superNodeAddress, state, header, chain, txs, receipts, receivedTxs, usedGas, mining)
}

// EIP1559Config reads the on-chain EIP-1559 parameters from the StakeManagerV4
// contract via eth_call. It satisfies the consensus.EIP1559Config interface,
// letting the miner fetch fresh values before building a new header instead of
// relying on chain.Config() mutations from the (one-block-lagged) verify path.
// A parameter that cannot be read takes its default.
func (c *Clique) EIP1559Config(chain consensus.ChainHeaderReader, parent *types.Header) (*consensus.EIP1559Params, error) {
	p, _, err := c.kip1559Params(chain, parent)
	return p, err
}

// eip1559Vanity returns the extra-data vanity of the child of parent from
// London on: the KIP-1559 parameters StakeManager has at parent's state, base
// fee floor [0:16], elasticity multiplier [16:24] and base fee change
// denominator [24:32]. Prepare writes it and verifyEIP1559Vanity checks it, so
// a block the engine builds is a block the engine imports.
func (c *Clique) eip1559Vanity(chain consensus.ChainHeaderReader, parent *types.Header) ([]byte, error) {
	p, err := c.EIP1559Config(chain, parent)
	if err != nil {
		return nil, err
	}
	if p.BaseFee.BitLen() > 128 {
		return nil, fmt.Errorf("kip1559: base fee floor %v does not fit the vanity", p.BaseFee)
	}
	vanity := make([]byte, extraVanity)
	p.BaseFee.FillBytes(vanity[0:16])
	binary.BigEndian.PutUint64(vanity[16:24], p.ElasticityMultiplier)
	binary.BigEndian.PutUint64(vanity[24:32], p.BaseFeeChangeDenominator)
	return vanity, nil
}

// VerifyHeaderState implements consensus.StateHeaderVerifier: the KIP-1559
// parameters in the vanity of every London header, and the validator set and
// system-contract addresses in the body of a span-boundary header, have to be
// the ones in state at the parent.
func (c *Clique) VerifyHeaderState(chain consensus.ChainHeaderReader, header *types.Header) error {
	if err := c.verifyEIP1559Vanity(chain, header); err != nil {
		return err
	}
	return c.verifySpanExtra(chain, header)
}

// verifyEIP1559Vanity checks the KIP-1559 parameters in the vanity. From London
// on, header verification prices a block with the KIP-1559 parameters in its own
// vanity, and the next block starts from the floor in it. This checks those are
// the ones StakeManager has at the parent, so a proposer cannot set its own base
// fee. Like Prepare, a parameter the contract does not provide takes its default.
func (c *Clique) verifyEIP1559Vanity(chain consensus.ChainHeaderReader, header *types.Header) error {
	if !chain.Config().IsLondon(header.Number) || c.contractClient == nil {
		return nil
	}
	if len(header.Extra) < extraVanity {
		return errMissingVanity
	}
	parent := chain.GetHeader(header.ParentHash, header.Number.Uint64()-1)
	if parent == nil {
		return consensus.ErrUnknownAncestor
	}
	want, err := c.eip1559Vanity(chain, parent)
	if err != nil {
		return fmt.Errorf("block %d: KIP-1559 parameters unreadable at parent %x: %w", header.Number, header.ParentHash, err)
	}
	if have := header.Extra[:extraVanity]; !bytes.Equal(have, want) {
		return fmt.Errorf("%w: block %d has %x, want %x", errMismatchingEIP1559Params, header.Number, have, want)
	}
	return nil
}

// NextBaseFeeFloor returns the base fee floor the child of parent is priced
// with, as StakeManager's schedule has it at parent's state. It implements
// consensus.BaseFeeFloorReader; ok is false when the parameters could not be
// read from the contract, rather than reporting the default.
func (c *Clique) NextBaseFeeFloor(chain consensus.ChainHeaderReader, parent *types.Header) (*big.Int, bool) {
	p, ok := c.NextEIP1559Params(chain, parent)
	if !ok {
		return nil, false
	}
	return p.BaseFee, true
}

// NextEIP1559Params returns the KIP-1559 parameters the child of parent is
// priced with, as StakeManager's schedule has them at parent's state. It
// implements consensus.EIP1559ParamsReader; ok is false when any of them could
// not be read from the contract, rather than reporting the defaults.
func (c *Clique) NextEIP1559Params(chain consensus.ChainHeaderReader, parent *types.Header) (*consensus.EIP1559Params, bool) {
	p, complete, err := c.kip1559Params(chain, parent)
	if err != nil || !complete {
		return nil, false
	}
	return p, true
}

// kip1559Params returns the KIP-1559 parameters of the child of parent, and
// whether all of them were read from StakeManager. The values at a block's
// state never change, so complete reads are cached by parent's hash and shared
// by block building and the transaction pool.
func (c *Clique) kip1559Params(chain consensus.ChainHeaderReader, parent *types.Header) (*consensus.EIP1559Params, bool, error) {
	if p, ok := c.kip1559.Get(parent.Hash()); ok {
		p.BaseFee = new(big.Int).Set(p.BaseFee)
		return &p, true, nil
	}
	number := parent.Number.Uint64()
	snap, err := c.snapshot(chain, number, parent.Hash(), nil)
	if err != nil {
		return nil, false, err
	}
	cfg := eip1559.DefaultEIP1559Config()
	stakeManager := snap.SystemContracts.StakeManager
	if stakeManager == (common.Address{}) || c.contractClient == nil {
		return &consensus.EIP1559Params{
			ElasticityMultiplier:     cfg.ElasticityMultiplier,
			BaseFee:                  cfg.BaseFee,
			BaseFeeChangeDenominator: cfg.BaseFeeChangeDenominator,
		}, false, nil
	}

	// The getters read the state at the given header's parent. The header being
	// built does not exist yet, so stand in for it with one that points at
	// parent: the parameters are then read at the parent block (N-1). Prepare
	// writes them into the vanity of the block.
	next := &types.Header{ParentHash: parent.Hash(), Number: new(big.Int).Add(parent.Number, common.Big1)}
	ctx := context.Background()
	complete := true
	if elasticity, err := c.contractClient.GetActiveElasticityMultiplier(ctx, next, stakeManager); err == nil && elasticity != nil && elasticity.Sign() > 0 {
		cfg.ElasticityMultiplier = elasticity.Uint64()
	} else {
		complete = false
	}
	if minFee, err := c.contractClient.GetActiveBaseFee(ctx, next, stakeManager); err == nil && minFee != nil && minFee.Sign() > 0 {
		cfg.BaseFee = minFee
	} else {
		complete = false
	}
	if denom, err := c.contractClient.GetActiveBaseFeeChangeDenominator(ctx, next, stakeManager); err == nil && denom != nil && denom.Sign() > 0 {
		cfg.BaseFeeChangeDenominator = denom.Uint64()
	} else {
		complete = false
	}

	// Safety: elasticity must be at least 1 to avoid division by zero.
	if cfg.ElasticityMultiplier == 0 {
		cfg.ElasticityMultiplier = params.ElasticityMultiplier
	}

	p := consensus.EIP1559Params{
		ElasticityMultiplier:     cfg.ElasticityMultiplier,
		BaseFee:                  cfg.BaseFee,
		BaseFeeChangeDenominator: cfg.BaseFeeChangeDenominator,
	}
	if complete {
		c.kip1559.Add(parent.Hash(), consensus.EIP1559Params{
			ElasticityMultiplier:     p.ElasticityMultiplier,
			BaseFee:                  new(big.Int).Set(p.BaseFee),
			BaseFeeChangeDenominator: p.BaseFeeChangeDenominator,
		})
	}
	return &p, complete, nil
}

// SetEthAPI injects the EthAPI so the engine can fetch block headers for validator selection.
func (c *Clique) SetEthAPI(ethAPI EthAPI) {
	c.lock.Lock()
	c.ethAPI = ethAPI
	c.lock.Unlock()
}

// SetContractClient injects a ContractClient so the engine can call PoSA smart contracts.
// Must be called after New() and before the engine starts processing Chaophraya blocks.
func (c *Clique) SetContractClient(cc ContractClient) {
	c.lock.Lock()
	defer c.lock.Unlock()

	c.contractClient = cc
	if cc != nil {
		cc.SetSigner(c.signer)
		// If already authorized, inject the signer into the new contractClient.
		if c.val != (common.Address{}) && c.signTxFn != nil {
			cc.Inject(c.val, c.signTxFn)
		}
	}
}

// Seal implements consensus.Engine, attempting to create a sealed block using
// the local signing credentials.
func (c *Clique) Seal(chain consensus.ChainHeaderReader, block *types.Block, results chan<- *types.Block, stop <-chan struct{}) error {
	header := block.Header()

	// Sealing the genesis block is not supported
	number := header.Number.Uint64()

	if number == 0 {
		return errUnknownBlock
	}
	// For 0-period chains, refuse to seal empty blocks (no reward but would spin sealing)
	if c.config.Clique.Period == 0 && len(block.Transactions()) == 0 {
		log.Info("Sealing paused, waiting for transactions")
		return nil
	}
	// Don't hold the signer fields for the entire sealing procedure
	c.lock.RLock()
	signer, signFn := c.val, c.signFn
	c.lock.RUnlock()

	if signFn == nil {
		return errors.New("signer not authorized")
	}
	// Bail out if we're unauthorized to sign a block
	snap, err := c.snapshot(chain, number-1, header.ParentHash, nil)
	if err != nil {
		return err
	}

	// Authorization check: pre-Chaophraya requires Signers membership;
	// post-Chaophraya also allows OfficialNode/SuperNode.
	if !chain.Config().IsChaophraya(header.Number) {
		if _, authorized := snap.Signers[signer]; !authorized {
			return errUnauthorizedSigner
		}
	} else {
		if _, authorized := snap.Signers[signer]; !authorized &&
			signer != snap.SystemContracts.OfficialNode &&
			signer != snap.SystemContracts.SuperNode {
			return errUnauthorizedSigner
		}
	}

	// If we're amongst the recent signers, wait for the next block (pre-Chaophraya only)
	if !chain.Config().IsChaophraya(header.Number) {
		for seen, recent := range snap.Recents {
			if recent == signer {
				// Signer is among recents, only fail if the current block doesn't shift it out
				if limit := uint64(len(snap.Signers)/2 + 1); number < limit || seen > number-limit {
					log.Info("Signed recently, must wait for others")
					return nil
				}
			}
		}
	}

	// Sweet, the protocol permits us to sign the block, wait for our time
	delay := time.Until(time.Unix(int64(header.Time), 0))
	slashed := false
	var backupRelease time.Time // zero unless the late in-turn rule applies
	if chain.Config().IsChaophraya(header.Number) {
		// The jitter exists so that two backups do not release at the same
		// instant, the loser seeing the winner's block and standing down. From
		// Zurich there is never more than one: Basel moved the official-node slot
		// to the super-node, so parseSpanExtra zeroes OfficialNode on every span
		// boundary, and the out-of-turn check further down lets nobody but
		// OfficialNode/SuperNode publish. With a single producer the jitter has
		// nothing to separate - it is 0-500ms spent on every backup block, half a
		// slot at a 1s period - and dropping it makes the release deterministic,
		// which is what the out-of-turn wait window below has to be tuned against.
		if isNoturnDifficulty(header.Difficulty) && !chain.Config().IsZurich(header.Number) {
			delay += time.Duration(rand.Int63n(int64(wiggleTime)))
		}
		sctx := context.Background()
		inturnSigner := snap.getInturnSigner(header.Number.Uint64())
		currentSpan, err := c.contractClient.GetCurrentSpan(sctx, header, c.getValidatorContract(header))
		if err != nil {
			return err
		}
		if isSpanFirstBlock(chain.Config(), header.Number) {
			currentSpan = new(big.Int).Add(currentSpan, common.Big1)
		}
		slashed, err = c.contractClient.IsSlashed(snap.SystemContracts.SlashManager, chain, inturnSigner, currentSpan, header)
		if err != nil {
			return err
		}
		if chain.Config().IsZurich(header.Number) && isInturnDifficulty(header.Difficulty) && !slashed {
			if backupRelease, err = c.backupReleaseTime(chain, snap, header); err != nil {
				return err
			}
		}
	} else {
		if header.Difficulty.Cmp(diffNoTurn) == 0 {
			// It's not our turn explicitly to sign, delay it a bit
			wiggle := time.Duration(len(snap.Signers)/2+1) * wiggleTime
			delay += time.Duration(rand.Int63n(int64(wiggle)))
			log.Trace("Out-of-turn signing requested", "wiggle", common.PrettyDuration(wiggle))
		}
	}

	// Sign all the things!
	sighash, err := signFn(accounts.Account{Address: signer}, accounts.MimetypeClique, CliqueRLP(header))
	if err != nil {
		return err
	}

	copy(header.Extra[len(header.Extra)-extraSeal:], sighash)

	// Wait until sealing is terminated or delay timeout
	log.Trace("Waiting for slot to sign and propagate", "delay", common.PrettyDuration(delay))

	go func() {
		select {
		case <-stop:
			return
		case <-time.After(delay):
		}
		// From Zurich a late in-turn signer does not publish over the backup block.
		// The backup releases its block one period after the slot; an in-turn block
		// that goes out later than that less inturnLateMargin cannot stop it, and
		// once both exist the in-turn block wins the fork choice on difficulty and
		// reorgs the backup block out of every node that already imported it. So
		// wait for the backup block instead and drop this one when it lands; if
		// nothing arrives within a period the backup is down and the block is
		// published anyway so the chain keeps moving.
		if !backupRelease.IsZero() && !time.Now().Before(backupRelease.Add(-inturnLateMargin)) {
			until := backupRelease
			if now := time.Now(); now.After(until) {
				until = now
			}
			until = until.Add(time.Duration(chain.Config().GetBlockPeriod(header.Number)) * time.Second)
			log.Warn("In-turn block is late, waiting for the backup block before publishing", "number", number,
				"late", common.PrettyDuration(time.Since(backupRelease)), "until", common.PrettyDuration(time.Until(until)))
			found, stopped := waitForCompetingBlock(chain, number, until, inturnLatePoll, stop)
			if stopped {
				return
			}
			if found {
				log.Warn("Backup block already at this height, dropping the late in-turn block", "number", number)
				return
			}
			log.Warn("No backup block arrived, publishing the late in-turn block", "number", number)
		}
		// Post-Chaophraya: out-of-turn or slashed-inturn sealing waits an extra window,
		// after which only OfficialNode/SuperNode are permitted to publish the block.
		if chain.Config().IsChaophraya(header.Number) && (!isInturnDifficulty(header.Difficulty) || slashed) {
			// The window has to outlast the slot the in-turn signer still owns, so
			// from Zurich it is one block period rather than an absolute 2s: at a 1s
			// period the constant idles two whole slots on every block the in-turn
			// signer misses. A slashed in-turn signer never publishes at all - the
			// check below blocks it on its own node - so nothing can arrive late and
			// the window stays zero.
			waitTime := 2 * time.Second
			if chain.Config().IsZurich(header.Number) {
				waitTime = time.Duration(chain.Config().GetBlockPeriod(header.Number)) * time.Second
			}
			if slashed {
				waitTime = 0
			}
			select {
			case <-stop:
				return
			case <-time.After(waitTime):
				if signer != snap.SystemContracts.OfficialNode && signer != snap.SystemContracts.SuperNode {
					<-stop
					return
				}
			}
		}
		select {
		case results <- block.WithSeal(header):
		default:
			log.Warn("Sealing result is not read by miner", "sealhash", SealHash(header))
		}
	}()
	return nil
}

// CalcDifficulty is the difficulty adjustment algorithm. It returns the difficulty
// that a new block should have:“
// * DIFF_NOTURN(2) if BLOCK_NUMBER % SIGNER_COUNT != SIGNER_INDEX
// * DIFF_INTURN(1) if BLOCK_NUMBER % SIGNER_COUNT == SIGNER_INDEX
func (c *Clique) CalcDifficulty(chain consensus.ChainHeaderReader, time uint64, parent *types.Header) *big.Int {
	snap, err := c.snapshot(chain, parent.Number.Uint64(), parent.Hash(), nil)
	if err != nil {
		return nil
	}
	c.lock.RLock()
	signer := c.val
	c.lock.RUnlock()
	return calcDifficulty(snap, signer)
}

func calcDifficulty(snap *Snapshot, signer common.Address) *big.Int {
	if snap.inturn(snap.Number+1, signer) {
		return new(big.Int).Set(diffInTurn)
	}
	return new(big.Int).Set(diffNoTurn)
}

// backupReleaseTime returns the instant the backup signer publishes its block
// for header's height: the slot time derived from the parent (its timestamp plus
// the period, plus the penalty that follows an out-of-turn super-node block) plus
// the out-of-turn window of one period. It is derived from the parent rather than
// from header.Time because Prepare floors header.Time to the wall clock once the
// node is behind, which would hide how late the block really is.
func (c *Clique) backupReleaseTime(chain consensus.ChainHeaderReader, snap *Snapshot, header *types.Header) (time.Time, error) {
	parent := chain.GetHeader(header.ParentHash, header.Number.Uint64()-1)
	if parent == nil {
		return time.Time{}, consensus.ErrUnknownAncestor
	}
	period := c.config.GetBlockPeriod(header.Number)
	slot := parent.Time + period
	penalised, err := c.isPreviousBlockSlashed(chain, snap, parent, header)
	if err != nil {
		return time.Time{}, err
	}
	if penalised {
		slot += 2
	}
	return time.Unix(int64(slot+period), 0), nil
}

// waitForCompetingBlock polls the canonical chain for a block at number until one
// appears, until passes, or stop is closed. It reports whether a block was found
// and whether the wait was cut short by stop.
func waitForCompetingBlock(chain consensus.ChainHeaderReader, number uint64, until time.Time, poll time.Duration, stop <-chan struct{}) (found bool, stopped bool) {
	deadline := time.NewTimer(time.Until(until))
	defer deadline.Stop()
	ticker := time.NewTicker(poll)
	defer ticker.Stop()
	for {
		if chain.GetHeaderByNumber(number) != nil {
			return true, false
		}
		select {
		case <-stop:
			return false, true
		case <-deadline.C:
			return chain.GetHeaderByNumber(number) != nil, false
		case <-ticker.C:
		}
	}
}

// SealHash returns the hash of a block prior to it being sealed.
func (c *Clique) SealHash(header *types.Header) common.Hash {
	return SealHash(header)
}

// Close implements consensus.Engine. It's a noop for clique as there are no background threads.
func (c *Clique) Close() error {
	return nil
}

// SealHash returns the hash of a block prior to it being sealed.
func SealHash(header *types.Header) (hash common.Hash) {
	hasher := keccak.NewLegacyKeccak256()
	encodeSigHeader(hasher, header)
	hasher.(crypto.KeccakState).Read(hash[:])
	return hash
}

// CliqueRLP returns the rlp bytes which needs to be signed for the proof-of-authority
// sealing. The RLP to sign consists of the entire header apart from the 65 byte signature
// contained at the end of the extra data.
//
// Note, the method requires the extra data to be at least 65 bytes, otherwise it
// panics. This is done to avoid accidentally using both forms (signature present
// or not), which could be abused to produce different hashes for the same header.
func CliqueRLP(header *types.Header) []byte {
	b := new(bytes.Buffer)
	encodeSigHeader(b, header)
	return b.Bytes()
}

// getVoteAddr returns the address being voted on in a header.
// Post-Erawan the vote address is packed into MixDigest (right-aligned, 20 bytes).
// Pre-Erawan it lives in Coinbase.
func getVoteAddr(chainConfig *params.ChainConfig, header *types.Header) common.Address {
	if chainConfig.IsErawan(header.Number) {
		if big.NewInt(0).SetBytes(header.MixDigest[(common.HashLength-common.AddressLength):(common.HashLength-common.AddressLength)]).Cmp(common.Big0) == 0 {
			return common.BytesToAddress(header.MixDigest[(common.HashLength - common.AddressLength):])
		}
		return common.Address{}
	} else {
		return header.Coinbase
	}
}

// ParseAddressBytes decodes a packed sequence of 20-byte Ethereum addresses.
func ParseAddressBytes(b []byte) ([]*common.Address, error) {
	if len(b)%20 != 0 {
		return nil, errors.New("invalid address bytes")
	}
	result := make([]*common.Address, len(b)/20)
	for i := 0; i < len(b); i += 20 {
		address := make([]byte, 20)
		copy(address, b[i:i+20])
		addr := common.BytesToAddress(address)
		result[i/20] = &addr
	}
	return result, nil
}

func encodeSigHeader(w io.Writer, header *types.Header) {
	enc := []interface{}{
		header.ParentHash,
		header.UncleHash,
		header.Coinbase,
		header.Root,
		header.TxHash,
		header.ReceiptHash,
		header.Bloom,
		header.Difficulty,
		header.Number,
		header.GasLimit,
		header.GasUsed,
		header.Time,
		header.Extra[:len(header.Extra)-crypto.SignatureLength], // Yes, this will panic if extra is too short
		header.MixDigest,
		header.Nonce,
	}
	if header.BaseFee != nil {
		enc = append(enc, header.BaseFee)
	}
	// Post-merge header fields are bound into the seal hash so signatures stay
	// deterministic across the fork boundary. Each field is appended only when
	// present, mirroring the optional-field convention used by upstream EIP-1559+.
	if header.WithdrawalsHash != nil {
		enc = append(enc, header.WithdrawalsHash)
	}
	if header.BlobGasUsed != nil {
		enc = append(enc, header.BlobGasUsed)
	}
	if header.ExcessBlobGas != nil {
		enc = append(enc, header.ExcessBlobGas)
	}
	if header.ParentBeaconRoot != nil {
		enc = append(enc, header.ParentBeaconRoot)
	}
	if header.RequestsHash != nil {
		enc = append(enc, header.RequestsHash)
	}
	// BlockAccessListHash and SlotNumber stay out of the seal hash; verifyHeader
	// rejects both when non-nil on clique. A field added to types.Header has to be
	// either sealed here or rejected there.
	if err := rlp.Encode(w, enc); err != nil {
		panic("can't encode: " + err.Error())
	}
}

// getValidatorContract returns the active validator-set contract address for the given header.
// Post-ChaophrayaBangkok it returns ValidatorContractV2; otherwise ValidatorContract.
func (c *Clique) getValidatorContract(header *types.Header) common.Address {
	if c.config.ChaophrayaBangkokBlock != nil && c.config.IsChaophrayaBangkok(header.Number) {
		return c.config.Clique.ValidatorContractV2
	}
	return c.config.Clique.ValidatorContract
}

// --- PoSA contract helpers ---

// chainContext wraps a ChainHeaderReader and Engine to satisfy ctypes.ChainContext.
type chainContext struct {
	consensus.ChainHeaderReader
	clique consensus.Engine
}

func (c chainContext) Engine() consensus.Engine { return c.clique }

// slash sends a slash transaction for spoiledVal if it hasn't been slashed in the current span.
func (c *Clique) slash(spoiledVal common.Address, chain consensus.ChainHeaderReader, statedb *state.StateDB, header *types.Header, cx ctypes.ChainContext,
	txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool, snap *Snapshot) error {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	currentSpan, err := c.contractClient.GetCurrentSpan(ctx, header, c.getValidatorContract(header))
	if err != nil {
		return err
	}
	if isSpanFirstBlock(c.config, header.Number) {
		currentSpan = new(big.Int).Add(currentSpan, common.Big1)
	}
	slashed, err := c.contractClient.IsSlashed(snap.SystemContracts.SlashManager, chain, spoiledVal, currentSpan, header)
	if err != nil {
		return err
	}
	if slashed {
		return nil
	}
	return c.contractClient.Slash(snap.SystemContracts.SlashManager, spoiledVal, chain, statedb, header, cx, txs, receipts, receivedTxs, usedGas, mining, currentSpan)
}

// distributeIncoming drains the SystemAddress balance to the coinbase and calls
// the DistributeToValidator contract to record the reward on-chain.
func (c *Clique) distributeIncoming(val common.Address, statedb *state.StateDB, header *types.Header, cx ctypes.ChainContext,
	txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool, snap *Snapshot) error {
	coinbase := header.Coinbase
	balU256 := statedb.GetBalance(consensus.SystemAddress)
	if balU256.Sign() <= 0 {
		return nil
	}
	balance := balU256.ToBig()
	statedb.SubBalance(consensus.SystemAddress, balU256, tracing.BalanceChangeUnspecified)
	statedb.AddBalance(coinbase, balU256, tracing.BalanceIncreaseRewardTransactionFee)
	log.Debug("distribute to validator contract", "block hash", header.Hash(), "amount", balance)
	return c.contractClient.DistributeToValidator(snap.SystemContracts.StakeManager, balance, val, statedb, header, cx, txs, receipts, receivedTxs, usedGas, mining)
}

// commitSpan selects the next validator set and sends the CommitSpan transaction.
func (c *Clique) commitSpan(val common.Address, statedb *state.StateDB, header *types.Header, cx ctypes.ChainContext,
	txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool) error {
	validatorSet := c.getValidatorContract(header)
	parent := cx.GetHeader(header.ParentHash, header.Number.Uint64()-1)
	if parent == nil {
		return consensus.ErrUnknownAncestor
	}
	seedBlock, err := spanSeedHeader(cx, parent)
	if err != nil {
		return fmt.Errorf("commitSpan: %w", err)
	}
	newValidators, err := c.selectNextValidatorSet(validatorSet, parent, seedBlock)
	if err != nil {
		return fmt.Errorf("commitSpan: %w", err)
	}
	var validators []ctypes.MinimalVal
	for _, v := range newValidators {
		validators = append(validators, v.MinimalVal())
	}
	validatorBytes, err := rlp.EncodeToBytes(validators)
	if err != nil {
		return fmt.Errorf("commitSpan: encode validators: %w", err)
	}
	return c.contractClient.CommitSpan(validatorSet, val, statedb, header, cx, txs, receipts, receivedTxs, usedGas, mining, validatorBytes)
}

// Delay returns the remaining time the miner has to apply transactions to the
// block before it should stop and seal — i.e. the gap between now and the
// block's intended timestamp, minus the configured leftOver safety margin. A
// non-positive return value means the deadline has already passed; callers
// should treat it as "stop immediately".
//
// The chain parameter is accepted but unused on clique: the deadline is
// derivable purely from header.Time and the local wall clock. It is kept in the
// signature to stay aligned with upstream BSC's Delay() shape so a future
// BSC-style worker refactor can drop in cleanly without changing the engine
// API.
//
// BBT: deadline-interrupt — engine-side slot deadline used by the miner's
// scheduleStopTimer; type-asserted at the worker call site rather than added to
// consensus.Engine, to keep the change clique-scoped.
func (c *Clique) Delay(chain consensus.ChainHeaderReader, header *types.Header, leftOver time.Duration) time.Duration {
	_ = chain
	return time.Until(time.Unix(int64(header.Time), 0)) - leftOver
}

// IsInturn implements consensus.PoSA, reporting whether the local validator
// should produce the given header in-turn.
func (c *Clique) IsInturn(chain consensus.ChainHeaderReader, header *types.Header, signer common.Address) bool {
	number := header.Number.Uint64()
	snap, err := c.snapshot(chain, number-1, header.ParentHash, nil)
	if err != nil {
		return false
	}
	if chain.Config().IsChaophraya(header.Number) {
		if c.config.IsBasel(header.Number) && header.Number.Cmp(new(big.Int).Add(c.config.BaselBlock.Block, common.Big1)) == 0 {
			cpy := *snap
			cpy.SystemContracts.OfficialNode = common.Address{}
			cpy.SystemContracts.SuperNode = c.config.BaselBlock.SuperNode
			snap = &cpy
		}
		c.lock.RLock()
		val := c.val
		c.lock.RUnlock()
		if val != snap.getInturnSigner(number) && val != snap.SystemContracts.OfficialNode && val != snap.SystemContracts.SuperNode {
			return false
		}
		return true
	}
	return snap.inturn(number, signer)
}

// spanSeedHeader returns the block at parent.Number-5, whose hash seeds the next
// validator-set selection, found by following ParentHash on parent's own branch.
// Looking it up by number would read the node's current canonical chain instead,
// which is still the old branch while a reorg of more than 5 blocks is being
// imported: nodes would then derive different validator sets for the same block
// and split. On the canonical chain both lookups return the same header, so
// blocks already in the chain keep their validator sets.
func spanSeedHeader(chain consensus.ChainHeaderReader, parent *types.Header) (*types.Header, error) {
	// The seed block is parent.Number-5; refuse heights where that underflows.
	if parent.Number.Uint64() < 5 {
		return nil, fmt.Errorf("span seed: parent %d has no block at -5", parent.Number.Uint64())
	}
	header := parent
	// Step back 5 parents: parent.Number-5 on this branch.
	for range 5 {
		header = chain.GetHeader(header.ParentHash, header.Number.Uint64()-1)
		if header == nil {
			return nil, consensus.ErrUnknownAncestor
		}
	}
	return header, nil
}

// selectNextValidatorSet uses weighted-random selection over the eligible
// validators the validator-set contract holds at parent, seeded by the seed
// block hash, to produce a validator list for the next span.
func (c *Clique) selectNextValidatorSet(validatorSet common.Address, parent *types.Header, seedBlock *types.Header) ([]ctypes.Validator, error) {
	selectedProducers := make([]ctypes.Validator, 0)
	seedBytes := ToBytes32(seedBlock.Hash().Bytes()[:32])
	seed := int64(binary.BigEndian.Uint64(seedBytes[:]))
	r := rand.New(rand.NewSource(seed))
	newValidators, err := c.contractClient.GetEligibleValidators(validatorSet, parent.Hash(), parent.Number.Uint64())
	if err != nil {
		return nil, fmt.Errorf("getEligibleValidators: %w", err)
	}
	// An empty list has nothing to pick from: newValidators[index] below
	// would index out of range.
	if len(newValidators) == 0 {
		return nil, errNoEligibleValidators
	}
	votingPower := make([]uint64, len(newValidators))
	for idx, validator := range newValidators {
		votingPower[idx] = uint64(validator.VotingPower)
	}
	weightedRanges, totalVotingPower := createWeightedRanges(votingPower)
	for i := uint64(0); i < c.config.Clique.Span; i++ {
		targetWeight := randomRangeInclusive(1, totalVotingPower, r)
		index := binarySearch(weightedRanges, targetWeight)
		selectedProducers = append(selectedProducers, *newValidators[index])
	}
	return selectedProducers[:c.config.Clique.Span], nil
}

// ToBytes32 left-pads x into a [32]byte array.
func ToBytes32(x []byte) [32]byte {
	var y [32]byte
	copy(y[32-len(x):], x)
	return y
}

func binarySearch(array []uint64, search uint64) int {
	left := 0
	right := len(array) - 1
	for left < right {
		mid := (left + right) / 2
		if array[mid] < search {
			left = mid + 1
		} else {
			right = mid
		}
	}
	return left
}

// randomRangeInclusive produces unbiased pseudo random in the range [min, max]. Uses rand.Uint64() and can be seeded beforehand.
func randomRangeInclusive(min uint64, max uint64, r *rand.Rand) uint64 {
	if max <= min {
		return max
	}

	rangeLength := max - min + 1
	maxAllowedValue := math.MaxUint64 - math.MaxUint64%rangeLength - 1
	randomValue := r.Uint64()

	// reject anything that is beyond the reminder to avoid bias
	for randomValue >= maxAllowedValue {
		randomValue = r.Uint64()
	}

	return min + randomValue%rangeLength
}

func createWeightedRanges(weights []uint64) ([]uint64, uint64) {
	ranges := make([]uint64, len(weights))
	total := uint64(0)
	for i, w := range weights {
		total += w
		ranges[i] = total
	}
	return ranges, total
}

// --- Span / PoSA helpers ---

// isOnEpochStart returns true when number is an epoch-start block.
func isOnEpochStart(config *params.ChainConfig, number *big.Int) bool {
	return number.Uint64()%config.Clique.Epoch == 0
}

// isSpanBoundary returns true when the block at number carries the validator
// set and system-contract addresses of the span that starts at number+1.
func isSpanBoundary(config *params.ChainConfig, number *big.Int) bool {
	return isNextBlockPoS(config, number) && needToUpdateValidatorList(config, number)
}

// spanExtra returns the bytes a span-boundary header carries between the vanity
// and the seal: the validator set of the next span followed by the stake
// manager, slash manager and official-node (super-node from Basel) addresses,
// as the validator-set contract holds them at the header's parent. Prepare
// writes these bytes and verifySpanExtra checks them, so both read the contract
// at the same block.
func (c *Clique) spanExtra(header *types.Header) ([]byte, error) {
	var (
		next            = new(big.Int).Add(header.Number, common.Big1)
		newValidators   []*ctypes.Validator
		systemContracts *ctypes.SystemContracts
		err             error
	)
	// Read the validator-set contract in force at this header. The address
	// goes with the call: the engine works on more than one block at a time
	// (import, mining, header checks, traces of old blocks), so it cannot be
	// state the client keeps between calls.
	validatorSet := c.getValidatorContract(header)
	if c.config.IsBasel(header.Number) {
		newValidators, systemContracts, err = c.contractClient.GetCurrentValidatorsWithSuperNode(validatorSet, header.ParentHash, next)
	} else {
		newValidators, systemContracts, err = c.contractClient.GetCurrentValidators(validatorSet, header.ParentHash, next)
	}
	if err != nil {
		return nil, err
	}
	extra := make([]byte, 0, len(newValidators)*validatorBytesLength+contractBytesLength)
	for _, validator := range newValidators {
		extra = append(extra, validator.HeaderBytes()...)
	}
	extra = append(extra, systemContracts.StakeManager.Bytes()...)
	extra = append(extra, systemContracts.SlashManager.Bytes()...)
	if c.config.IsBasel(header.Number) {
		extra = append(extra, systemContracts.SuperNode.Bytes()...)
	} else {
		extra = append(extra, systemContracts.OfficialNode.Bytes()...)
	}
	return extra, nil
}

// verifySpanExtra checks, on a span-boundary header, that the validator set and system-contract addresses in the
// extra-data are the ones the validator-set contract holds at the parent. The
// snapshot adopts those bytes as the next span's validator set at header
// verification, which has no state to check them against; this runs from block
// validation once the parent has been executed, and rejects a header that names
// any other set. A contract read that fails is an error, not a pass.
func (c *Clique) verifySpanExtra(chain consensus.ChainHeaderReader, header *types.Header) error {
	if !isSpanBoundary(chain.Config(), header.Number) {
		return nil
	}
	if len(header.Extra) < extraVanity+extraSeal {
		return errMissingSignature
	}
	want, err := c.spanExtra(header)
	if err != nil {
		return fmt.Errorf("span block %d: validator set unreadable at parent %x: %w", header.Number, header.ParentHash, err)
	}
	if have := header.Extra[extraVanity : len(header.Extra)-extraSeal]; !bytes.Equal(have, want) {
		return errMismatchingSpanValidators
	}
	return nil
}

// isNextBlockPoS returns true when the block after number is a PoSA block.
func isNextBlockPoS(config *params.ChainConfig, number *big.Int) bool {
	return config.IsChaophraya(new(big.Int).Add(number, common.Big1))
}

// isSpanCommitmentBlock returns true when number is the mid-span commitment block (PoSA only).
func isSpanCommitmentBlock(config *params.ChainConfig, number *big.Int) bool {
	bigSpan := new(big.Int).SetUint64(config.Clique.Span)
	mod := new(big.Int).Mod(number, bigSpan)
	midSpan := new(big.Int).Add(new(big.Int).Div(bigSpan, common.Big2), common.Big1)
	return config.IsChaophraya(number) && mod.Cmp(midSpan) == 0
}

// isSpanFirstBlock returns true when number is the first block of a PoSA span.
func isSpanFirstBlock(config *params.ChainConfig, number *big.Int) bool {
	bigSpan := new(big.Int).SetUint64(config.Clique.Span)
	mod := new(big.Int).Mod(number, bigSpan)
	return config.IsChaophraya(number) && mod.Cmp(common.Big0) == 0
}

// isNextBlockASpanFirstBlock returns true when the block after number starts a new span.
func isNextBlockASpanFirstBlock(config *params.ChainConfig, number *big.Int) bool {
	bigSpan := new(big.Int).SetUint64(config.Clique.Span)
	nextBlock := new(big.Int).Add(number, common.Big1)
	mod := new(big.Int).Mod(nextBlock, bigSpan)
	return config.IsChaophraya(nextBlock) && mod.Cmp(common.Big0) == 0
}

// isNextBlockExactChaophrayaBlock returns true when number+1 is exactly the Chaophraya activation block.
func isNextBlockExactChaophrayaBlock(config *params.ChainConfig, number *big.Int) bool {
	nextBlock := new(big.Int).Add(number, common.Big1)
	return config.IsChaophraya(nextBlock) && config.ChaophrayaBlock.Cmp(nextBlock) == 0
}

// needToUpdateValidatorList returns true when the block at number should carry the next validator set.
func needToUpdateValidatorList(config *params.ChainConfig, number *big.Int) bool {
	return isNextBlockASpanFirstBlock(config, number) || isNextBlockExactChaophrayaBlock(config, number)
}

// isInturnDifficulty returns true if diff equals the in-turn difficulty.
func isInturnDifficulty(diff *big.Int) bool {
	return diff.Cmp(diffInTurn) == 0
}

// isNoturnDifficulty returns true if diff equals the out-of-turn difficulty.
func isNoturnDifficulty(diff *big.Int) bool {
	return diff.Cmp(diffNoTurn) == 0
}

// Ensure unused import for uint256 is satisfied (used in future Finalize balance ops).
var _ = (*uint256.Int)(nil)
