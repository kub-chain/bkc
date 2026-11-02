// Copyright 2021 The go-ethereum Authors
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

package eip1559

import (
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus"
	"github.com/ethereum/go-ethereum/consensus/misc"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/params"
)

// EIP1559Config holds configurable EIP-1559 parameters that can be read from
// the StakeManagerV4 contract storage. Zero values mean "use defaults".
type EIP1559Config struct {
	ElasticityMultiplier     uint64   // slot 9  — per-mille; gas target = gasLimit * 1000 / elasticity
	BaseFee                  *big.Int // slot 10 — floor for baseFee
	BaseFeeChangeDenominator uint64   // slot 16 — max base fee change per block = 1/denominator
}

// DefaultEIP1559Config returns the hardcoded default values.
func DefaultEIP1559Config() EIP1559Config {
	return EIP1559Config{
		ElasticityMultiplier:     params.ElasticityMultiplier,
		BaseFee:                  new(big.Int).SetUint64(params.InitialBaseFee),
		BaseFeeChangeDenominator: params.BaseFeeChangeDenominator,
	}
}

// ElasticityMultiplier returns the effective elasticity multiplier for config,
// falling back to the hardcoded default when unset.
func ElasticityMultiplier(config *params.ChainConfig) uint64 {
	if config.ElasticityMultiplier != 0 {
		return config.ElasticityMultiplier
	}
	return params.ElasticityMultiplier
}

// GasTarget returns the gas target of a block with the given gas limit, for an
// elasticity in per-mille: gasLimit * 1000 / elasticity, rounded down.
//
// The elasticity comes from a header's vanity or from the contract, so it is
// not trusted to be in range. A zero elasticity takes the default, a target
// that does not fit in a uint64 saturates, and the target is never below 1:
// CalcBaseFee divides by it.
func GasTarget(gasLimit, elasticity uint64) uint64 {
	if elasticity == 0 {
		elasticity = params.ElasticityMultiplier
	}
	target := new(big.Int).SetUint64(gasLimit)
	target.Mul(target, big.NewInt(params.ElasticityMultiplierDenominator))
	target.Div(target, new(big.Int).SetUint64(elasticity))
	if !target.IsUint64() {
		return math.MaxUint64
	}
	return max(target.Uint64(), 1)
}

// configParams returns the EIP-1559 parameters set in config, with the defaults
// for the ones it leaves unset.
func configParams(config *params.ChainConfig) EIP1559Config {
	eip1559 := DefaultEIP1559Config()
	if config.ElasticityMultiplier != 0 {
		eip1559.ElasticityMultiplier = config.ElasticityMultiplier
	}
	if config.BaseFee != nil {
		eip1559.BaseFee = new(big.Int).Set(config.BaseFee)
	}
	if config.BaseFeeChangeDenominator != 0 {
		eip1559.BaseFeeChangeDenominator = config.BaseFeeChangeDenominator
	}
	return eip1559
}

// HeaderParams returns the KIP-1559 parameters header was priced with. From
// London on, a clique header carries them in its extra-data vanity (see clique
// Prepare): base fee floor [0:16], elasticity multiplier [16:24], base fee change
// denominator [24:32], a zero taking the default. Any other header takes the
// parameters set in config.
func HeaderParams(config *params.ChainConfig, header *types.Header) EIP1559Config {
	if config.Clique == nil || !config.IsLondon(header.Number) || len(header.Extra) < 32 {
		return configParams(config)
	}
	eip1559 := DefaultEIP1559Config()
	if baseFee := new(big.Int).SetBytes(header.Extra[0:16]); baseFee.Sign() > 0 {
		eip1559.BaseFee = baseFee
	}
	if elasticity := binary.BigEndian.Uint64(header.Extra[16:24]); elasticity > 0 {
		eip1559.ElasticityMultiplier = elasticity
	}
	if denom := binary.BigEndian.Uint64(header.Extra[24:32]); denom > 0 {
		eip1559.BaseFeeChangeDenominator = denom
	}
	return eip1559
}

// VerifyEIP1559Header verifies some header attributes which were changed in EIP-1559,
// - gas limit check
// - basefee check
func VerifyEIP1559Header(config *params.ChainConfig, parent, header *types.Header) error {
	return VerifyEIP1559HeaderWithParams(config, configParams(config), parent, header)
}

// VerifyEIP1559HeaderWithParams is VerifyEIP1559Header with the header priced
// with the given parameters instead of the ones in config.
func VerifyEIP1559HeaderWithParams(config *params.ChainConfig, eip1559 EIP1559Config, parent, header *types.Header) error {
	// Verify that the gas limit remains within allowed bounds.
	//
	// Neither the fork nor a governance change of the elasticity rescales the gas
	// limit: only the gas target (gasLimit * 1000 / elasticity) moves, and the gas
	// limit keeps the usual per-block bound. Upstream multiplies the parent's limit
	// by the elasticity at the fork to keep the target continuous; on BKC that
	// would grow block capacity by the elasticity instead, 25% at 1250.
	if err := misc.VerifyGaslimit(parent.GasLimit, header.GasLimit); err != nil {
		return err
	}
	// Verify the header is not malformed
	if header.BaseFee == nil {
		return errors.New("header is missing baseFee")
	}
	// Verify the parent header is not malformed
	if config.IsLondon(parent.Number) && parent.BaseFee == nil {
		return errors.New("parent header is missing baseFee")
	}
	// Verify the baseFee is correct based on the parent header.
	expectedBaseFee := CalcBaseFeeWithParams(config, eip1559, parent)
	if header.BaseFee.Cmp(expectedBaseFee) != 0 {
		return fmt.Errorf("invalid baseFee: have %s, want %s, parentBaseFee %s, parentGasUsed %d",
			header.BaseFee, expectedBaseFee, parent.BaseFee, parent.GasUsed)
	}
	return nil
}

// CalcBaseFee calculates the basefee of the header.
//
// On clique after London the child is priced with the parameters in parent's
// vanity (see HeaderParams). The child's own parameters are read off StakeManager
// at parent's state and can differ from parent's when governance changes them;
// callers that have read them use CalcBaseFeeWithParams.
func CalcBaseFee(config *params.ChainConfig, parent *types.Header) *big.Int {
	return CalcBaseFeeWithParams(config, HeaderParams(config, parent), parent)
}

// CalcNextBaseFee calculates the basefee of the child of parent the way its
// producer does: on clique after London, with the KIP-1559 parameters engine
// reads off StakeManager at parent's state (consensus.EIP1559ParamsReader). On
// the block after a governance change those differ from the ones in parent's
// vanity that CalcBaseFee uses. When engine cannot read them it is CalcBaseFee.
func CalcNextBaseFee(config *params.ChainConfig, engine consensus.Engine, chain consensus.ChainHeaderReader, parent *types.Header) *big.Int {
	if reader, ok := engine.(consensus.EIP1559ParamsReader); ok && config.Clique != nil {
		if p, ok := reader.NextEIP1559Params(chain, parent); ok {
			return CalcBaseFeeWithParams(config, EIP1559Config{
				ElasticityMultiplier:     p.ElasticityMultiplier,
				BaseFee:                  p.BaseFee,
				BaseFeeChangeDenominator: p.BaseFeeChangeDenominator,
			}, parent)
		}
	}
	return CalcBaseFee(config, parent)
}

// CalcBaseFeeWithParams calculates the basefee of the child of parent, priced
// with the given parameters instead of the ones in config.
func CalcBaseFeeWithParams(config *params.ChainConfig, eip1559 EIP1559Config, parent *types.Header) *big.Int {
	// If the current block is the first EIP-1559 block, return the BaseFee.
	if !config.IsLondon(parent.Number) {
		return new(big.Int).Set(eip1559.BaseFee)
	}
	// KIP-1559: when governance changes the base fee floor, the block that first
	// carries the new floor starts from it directly instead of moving towards it
	// at 1/denominator per block. The parent's floor is in its extra-data vanity
	// [0:16] (see clique Prepare).
	if config.Clique != nil && len(parent.Extra) >= 16 {
		if parentFloor := new(big.Int).SetBytes(parent.Extra[:16]); parentFloor.Sign() > 0 && parentFloor.Cmp(eip1559.BaseFee) != 0 {
			return new(big.Int).Set(eip1559.BaseFee)
		}
	}

	var (
		parentGasTarget          = GasTarget(parent.GasLimit, eip1559.ElasticityMultiplier)
		parentGasTargetBig       = new(big.Int).SetUint64(parentGasTarget)
		baseFeeChangeDenominator = new(big.Int).SetUint64(eip1559.BaseFeeChangeDenominator)
	)
	// If the parent gasUsed is the same as the target, the baseFee remains unchanged.
	if parent.GasUsed == parentGasTarget {
		return new(big.Int).Set(parent.BaseFee)
	}
	if parent.GasUsed > parentGasTarget {
		// If the parent block used more gas than its target, the baseFee should increase.
		gasUsedDelta := new(big.Int).SetUint64(parent.GasUsed - parentGasTarget)
		x := new(big.Int).Mul(parent.BaseFee, gasUsedDelta)
		y := x.Div(x, parentGasTargetBig)
		baseFeeDelta := x.Div(y, baseFeeChangeDenominator)
		if baseFeeDelta.Cmp(common.Big1) < 0 {
			baseFeeDelta = common.Big1
		}

		newBaseFee := x.Add(parent.BaseFee, baseFeeDelta)
		if newBaseFee.Cmp(eip1559.BaseFee) < 0 {
			return new(big.Int).Set(eip1559.BaseFee)
		}
		return newBaseFee
	} else {
		// Otherwise if the parent block used less gas than its target, the baseFee should decrease.
		gasUsedDelta := new(big.Int).SetUint64(parentGasTarget - parent.GasUsed)
		x := new(big.Int).Mul(parent.BaseFee, gasUsedDelta)
		y := x.Div(x, parentGasTargetBig)
		baseFeeDelta := x.Div(y, baseFeeChangeDenominator)

		newBaseFee := x.Sub(parent.BaseFee, baseFeeDelta)
		if newBaseFee.Cmp(eip1559.BaseFee) < 0 {
			return new(big.Int).Set(eip1559.BaseFee)
		}
		return newBaseFee
	}
}

// MinTip returns the minimum gas tip a node asks for, given minPrice, the minimum
// gas price it is configured with (--miner.gasprice, --txpool.pricelimit), and the
// base fee of the block the tip is for (nil before London).
//
// Upstream treats minPrice as a minimum tip once London is active. On BKC
// (clique) it keeps its pre-London meaning, a minimum total gas price: the base
// fee counts towards it and only the rest is asked as tip. Otherwise a node
// configured with the pre-London 25 gwei minimum asks for 25 gwei on top of the
// KIP-1559 base fee, and mines no transaction paying less than baseFee + 25 gwei.
func MinTip(config *params.ChainConfig, minPrice, baseFee *big.Int) *big.Int {
	if minPrice == nil {
		return nil
	}
	if config.Clique == nil || baseFee == nil {
		return new(big.Int).Set(minPrice)
	}
	if tip := new(big.Int).Sub(minPrice, baseFee); tip.Sign() > 0 {
		return tip
	}
	return new(big.Int)
}
