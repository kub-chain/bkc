package london

import (
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/clique/hardfork"
)

type LondonParams struct {
	StakeManager common.Address
	LondonBlock  *big.Int
}

func New(params LondonParams) (hardfork.HardForkInstruction, error) {
	if params.StakeManager == (common.Address{}) {
		return hardfork.HardForkInstruction{}, fmt.Errorf("create London hardfork requires StakeManager address")
	}

	instruction := hardfork.HardForkInstruction{
		Name:    "London",
		Storage: make(map[common.Address]map[common.Hash]common.Hash),
		Code:    make(map[common.Address][]byte),
	}

	instruction.Code[params.StakeManager] = StakeManagerV4ByteCode

	burnCap := big.NewInt(0)                  // default burnCap: 0 = unlimited burning
	elasticityMultiplier := big.NewInt(1)     // default ElasticityMultiplier
	baseFee := big.NewInt(30000000000)        // default InitialBaseFee (30 Gwei)
	burnRatio := big.NewInt(150)              // default burnRatio (15.0%)
	baseFeeChangeDenominator := big.NewInt(100) // default BaseFeeChangeDenominator (max ~1% change/block)

	instruction.Storage[params.StakeManager] = map[common.Hash]common.Hash{
		common.BigToHash(big.NewInt(9)):  common.BigToHash(elasticityMultiplier),
		common.BigToHash(big.NewInt(10)): common.BigToHash(baseFee),
		common.BigToHash(big.NewInt(11)): common.BigToHash(burnCap),
		common.BigToHash(big.NewInt(12)): common.BigToHash(big.NewInt(0)), // totalBurned
		common.BigToHash(big.NewInt(13)): common.BigToHash(burnRatio),
		common.BigToHash(big.NewInt(16)): common.BigToHash(baseFeeChangeDenominator),
	}

	return instruction, nil
}
