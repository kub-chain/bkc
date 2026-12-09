package clique

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/clique/ctypes"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
)

// Contract Client for calling proof-of-stake smart contract on bkc

//go:generate mockgen -destination=./mock/contract_client_mock.go -package=mock . ContractClient
type ContractClient interface {

	// Set default signer for contract client
	SetSigner(signer types.Signer)

	// Inject config and things in to a client
	Inject(val common.Address, signTxFn ctypes.SignerTxFn)

	// Send slash transaction
	Slash(contract common.Address, spoiledVal common.Address, chain consensus.ChainHeaderReader, state *state.StateDB, header *types.Header, cx ctypes.ChainContext,
		txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool, currentSpan *big.Int) error

	// Call for a current span number
	GetCurrentSpan(ctx context.Context, header *types.Header, validatorSet common.Address) (*big.Int, error)

	// Send distribute reward transaction
	DistributeToValidator(contract common.Address, amount *big.Int, validator common.Address,
		state *state.StateDB, header *types.Header, chain ctypes.ChainContext,
		txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool) error

	// Send commit span transaction
	CommitSpan(validatorSet common.Address, val common.Address, state *state.StateDB, header *types.Header, chain ctypes.ChainContext,
		txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool, validatorBytes []byte) error

	// Call is signer slashed
	IsSlashed(contract common.Address, chain consensus.ChainHeaderReader, signer common.Address, span *big.Int, header *types.Header) (bool, error)

	// Call for current committed validators
	GetCurrentValidators(validatorSet common.Address, headerHash common.Hash, blockNumber *big.Int) ([]*ctypes.Validator, *ctypes.SystemContracts, error)

	// Call for current committed validators with super node
	GetCurrentValidatorsWithSuperNode(validatorSet common.Address, headerHash common.Hash, blockNumber *big.Int) ([]*ctypes.Validator, *ctypes.SystemContracts, error)

	// Call for eligible validators
	GetEligibleValidators(validatorSet common.Address, headerHash common.Hash, blockNumber uint64) ([]*ctypes.Validator, error)

	// Call for stake manager address
	GetStakeManagerStorage(ctx context.Context, header *types.Header, validatorSet common.Address) (common.Address, error)

	// Call for stake manager vault address
	GetStakeManagerVault(ctx context.Context, header *types.Header, stakeManager common.Address) (common.Address, error)

	// Call for nft contract address
	GetNftContract(ctx context.Context, header *types.Header, stakeManager common.Address) (common.Address, error)

	// Call for KKUB address
	GetKKUB(ctx context.Context, header *types.Header, stakeManager common.Address) (common.Address, error)

	// Call for slash threshold
	GetSlashThreshold(ctx context.Context, header *types.Header, slashManager common.Address) (*big.Int, error)

	// Call for slash epoch size
	GetSlashEpochSize(ctx context.Context, header *types.Header, slashManager common.Address) (*big.Int, error)

	// Call for solo slash rate
	GetSoloSlashRate(ctx context.Context, header *types.Header, stakeManagerStorage common.Address) (*big.Int, error)

	// Call for validator info from stake manager contract
	GetValidatorInfoValidatorShareContractByIndex(ctx context.Context, header *types.Header, stakeManagerStorage common.Address, index *big.Int) (common.Address, error)

	// Call for initial super node
	InitialSuperNode(stakeManager common.Address, validatorId uint64, superNodeAddress common.Address, state *state.StateDB, header *types.Header, chain ctypes.ChainContext,
		txs *[]*types.Transaction, receipts *[]*types.Receipt, receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool) error

	// Call for EIP-1559 elasticity multiplier
	GetElasticityMultiplier(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error)

	// Call for EIP-1559 elasticity multiplier, resolved against its schedule
	GetActiveElasticityMultiplier(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error)

	// Call for EIP-1559 base fee
	GetActiveBaseFee(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error)

	// Call for EIP-1559 base fee change denominator
	GetBaseFeeChangeDenominator(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error)

	// Call for EIP-1559 base fee change denominator, resolved against its schedule
	GetActiveBaseFeeChangeDenominator(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error)

	// Call for burn ratio
	GetBurnRatio(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error)

	// Call for active burn ratio
	GetActiveBurnRatio(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error)

	// Call for burn cap
	GetBurnCap(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error)

	// Call for total burned
	GetTotalBurned(ctx context.Context, header *types.Header, stakeManager common.Address) (*big.Int, error)

	// Seed the KIP-1559 parameters at the London fork, as a system transaction
	// so the activation leaves a receipt and an event
	InitKIP1559Params(stakeManager common.Address,
		state *state.StateDB, header *types.Header, chain ctypes.ChainContext,
		txs *[]*types.Transaction, receipts *[]*types.Receipt,
		receivedTxs *[]*types.Transaction, usedGas *uint64, mining bool) error
}
