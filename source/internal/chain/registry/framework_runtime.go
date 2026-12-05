package registry

import (
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// The MetaMask v1.3.0 broadcast artifacts pin the CREATE2 inputs and constructor
// arguments. testdata/grantframework/generate.go replays them to derive these
// runtime hashes. Manager and implementation cache the deployment chain ID and
// EIP-712 domain separator in immutable runtime code.
var frameworkDomainRuntime = map[core.ChainID][2]common.Hash{
	core.Mainnet: {
		common.HexToHash("0x762a7ccac3fba1fce7751870298c097c0d050451d9b4a1f0935e65dc4078d1d3"),
		common.HexToHash("0x0b77e469f5603ed1e9ff0e7ee56238b61a8cf7cb3185b33e53e2eeaad50109ab"),
	},
	core.Sepolia: {
		common.HexToHash("0x49c7f94924ffb53300b7e8ee613814d5ba587fd886177f1e72b3203bf17da673"),
		common.HexToHash("0x9270f73d98e7ed6978677bf0550038289efd510e67e700d024502d62510fc1e4"),
	},
	core.Anvil: {
		common.HexToHash("0x307f03caef91541498fa6525bda9749aa20f35f4f8c44320720b1a8fa12a5e95"),
		common.HexToHash("0x985e0f70ece8cb9ad91e41f4c4d389f7debc5226f070748925298a697c4c7d2f"),
	},
	core.BaseSepolia: {
		common.HexToHash("0xa6f025f7bb23ddc0e2546eec56400672c3dfac88c12963bfeb2b5e1121aeee4a"),
		common.HexToHash("0x83805f9ac7395294043b10c3b7c1839b7e4582a3e693028c36df84978b09d4e2"),
	},
	core.OPSepolia: {
		common.HexToHash("0x6cce150eb60aa2eaaf186b1ec3cf40e9266a63b08918f50274cfa55034088f48"),
		common.HexToHash("0x9d71e8749e123ade3310cbab813a837f7b2ffff8608aeddb0619a78f64a95663"),
	},
	core.ArbitrumSepolia: {
		common.HexToHash("0x890f38b0b962c5c171a0bebe053b14e641633b3cecb899f50ad1aec340c12204"),
		common.HexToHash("0x7f8a570cc9ebfd8d4dd86c7cc482bb30e9c669cc281352b131c94291747a58c8"),
	},
}

var frameworkEnforcerRuntime = map[string]common.Hash{
	NativeTokenTransferAmountEnforcer: common.HexToHash("0x85eecf45ca587f7c630d2a4b037bfd89790ca1c80787264f27cf20f506f7ee47"),
	NativeTokenPeriodTransferEnforcer: common.HexToHash("0xa7154b218ef65120a6573b9785074631478a2c08e0a9efd9a8f6e103fc84bb0f"),
	ERC20TransferAmountEnforcer:       common.HexToHash("0xa9104d82ccfcdb251f90da0f1b49f36432d574925f72ed4cb97bec5b3a94cd54"),
	ERC20PeriodTransferEnforcer:       common.HexToHash("0xd9a721435a13aaa562f7e6c7f7d062170a725ffdb7dd7c1e30798194ee9e186c"),
	AllowedTargetsEnforcer:            common.HexToHash("0x70e128c26997cf42e91e128d24465d23f86e569fec044d304cefc93044f46600"),
	AllowedCalldataEnforcer:           common.HexToHash("0x26a87ea53c698e47fbea2566d50d18964062d0c74bd0baebc60316393461bf84"),
	ExactCalldataEnforcer:             common.HexToHash("0x22eef3e73397f97581331630b2783433d7290d6af7cea46214762283c2c15ab2"),
	TimestampEnforcer:                 common.HexToHash("0x1da353833766081398664c131a50988f6f7190d6a1a974f497607b974705900c"),
	NonceEnforcer:                     common.HexToHash("0x7bbb80e3cd46e4a1cee4c2cbf712f6de0aa06f9bce616c39e1358210ee023ad8"),
	ValueLteEnforcer:                  common.HexToHash("0x825495cede463ecea97c3c6c2bee85d5a4645906e1f0498a9432b39f43cfad19"),
	RedeemerEnforcer:                  common.HexToHash("0x0acea3889e6bab48774ee99ed9ada1b91875bde5a15976330063e91998e84228"),
}

// MatchesFrameworkCode reports whether code is v1.3.0 runtime for addr on chainID.
func MatchesFrameworkCode(chainID core.ChainID, addr core.Address, code []byte) bool {
	name, ok := FrameworkName(addr)
	if !ok || !chainID.IsAllowed() || len(code) == 0 {
		return false
	}
	hash := crypto.Keccak256Hash(code)
	index := 0
	switch name {
	case DelegationManager:
	case EIP7702StatelessDeleGator:
		index = 1
	default:
		return hash == frameworkEnforcerRuntime[name]
	}
	if chainID == core.Anvil {
		// Local Anvil may copy a public chain's runtime. EIP-712 recomputes
		// the domain separator when the cached chain ID differs from CHAINID.
		for _, hashes := range frameworkDomainRuntime {
			if hash == hashes[index] {
				return true
			}
		}
		return false
	}
	return hash == frameworkDomainRuntime[chainID][index]
}
