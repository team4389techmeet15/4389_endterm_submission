package registry

import (
	"slices"

	"accesslayer/internal/core"
)

// MetaMask Delegation Framework v1.3.0 contract names (DT-36 / DT-39).
const (
	DelegationManager                 = "DelegationManager"
	EIP7702StatelessDeleGator         = "EIP7702StatelessDeleGator"
	EIP7702StatelessDeleGatorImpl     = "EIP7702StatelessDeleGatorImpl"
	NativeTokenTransferAmountEnforcer = "NativeTokenTransferAmountEnforcer"
	NativeTokenPeriodTransferEnforcer = "NativeTokenPeriodTransferEnforcer"
	ERC20TransferAmountEnforcer       = "ERC20TransferAmountEnforcer"
	ERC20PeriodTransferEnforcer       = "ERC20PeriodTransferEnforcer"
	AllowedTargetsEnforcer            = "AllowedTargetsEnforcer"
	AllowedCalldataEnforcer           = "AllowedCalldataEnforcer"
	ExactCalldataEnforcer             = "ExactCalldataEnforcer"
	TimestampEnforcer                 = "TimestampEnforcer"
	NonceEnforcer                     = "NonceEnforcer"
	ValueLteEnforcer                  = "ValueLteEnforcer"
	RedeemerEnforcer                  = "RedeemerEnforcer"
)

// FrameworkContract identifies one deterministic CREATE2 contract of the
// MetaMask Delegation Framework v1.3.0.
type FrameworkContract struct {
	Name    string
	Address core.Address
}

// CREATE2Deployer is the canonical deterministic deployer used by the
// MetaMask Delegation Framework v1.3.0 on Sepolia and Anvil.
var CREATE2Deployer = mustChecksumAddress("0x4e59b44847b379578588920cA78FbF26c0B4956C")

var frameworkContracts = []FrameworkContract{
	{Name: DelegationManager, Address: mustChecksumAddress("0xdb9B1e94B5b69Df7e401DDbedE43491141047dB3")},
	{Name: EIP7702StatelessDeleGator, Address: mustChecksumAddress("0x63c0c19a282a1B52b07dD5a65b58948A07DAE32B")},
	{Name: NativeTokenTransferAmountEnforcer, Address: mustChecksumAddress("0xF71af580b9c3078fbc2BBF16FbB8EEd82b330320")},
	{Name: NativeTokenPeriodTransferEnforcer, Address: mustChecksumAddress("0x9BC0FAf4Aca5AE429F4c06aEEaC517520CB16BD9")},
	{Name: ERC20TransferAmountEnforcer, Address: mustChecksumAddress("0xf100b0819427117EcF76Ed94B358B1A5b5C6D2Fc")},
	{Name: ERC20PeriodTransferEnforcer, Address: mustChecksumAddress("0x474e3Ae7E169e940607cC624Da8A15Eb120139aB")},
	{Name: AllowedTargetsEnforcer, Address: mustChecksumAddress("0x7F20f61b1f09b08D970938F6fa563634d65c4EeB")},
	{Name: AllowedCalldataEnforcer, Address: mustChecksumAddress("0xc2b0d624c1c4319760C96503BA27C347F3260f55")},
	{Name: ExactCalldataEnforcer, Address: mustChecksumAddress("0x99F2e9bF15ce5eC84685604836F71aB835DBBdED")},
	{Name: TimestampEnforcer, Address: mustChecksumAddress("0x1046bb45C8d673d4ea75321280DB34899413c069")},
	{Name: NonceEnforcer, Address: mustChecksumAddress("0xDE4f2FAC4B3D87A1d9953Ca5FC09FCa7F366254f")},
	{Name: ValueLteEnforcer, Address: mustChecksumAddress("0x92Bf12322527cAA612fd31a0e810472BBB106A8F")},
	{Name: RedeemerEnforcer, Address: mustChecksumAddress("0xE144b0b2618071B4E56f746313528a669c7E65c5")},
}

var frameworkByName = func() map[string]core.Address {
	m := make(map[string]core.Address, len(frameworkContracts)+1)
	for _, c := range frameworkContracts {
		m[c.Name] = c.Address
	}
	m[EIP7702StatelessDeleGatorImpl] = m[EIP7702StatelessDeleGator]
	return m
}()

var frameworkByAddr = func() map[core.Address]string {
	m := make(map[core.Address]string, len(frameworkContracts))
	for _, c := range frameworkContracts {
		m[c.Address] = c.Name
	}
	return m
}()

// Framework returns a copy of all verified MetaMask Delegation Framework v1.3.0 contracts.
func Framework() []FrameworkContract {
	return slices.Clone(frameworkContracts)
}

// FrameworkAddress returns the verified address for a named framework contract,
// or the zero address if unknown. Both EIP7702StatelessDeleGator and
// EIP7702StatelessDeleGatorImpl resolve to the stateless delegator implementation.
func FrameworkAddress(name string) core.Address {
	return frameworkByName[name]
}

// FrameworkName returns the contract name for addr if it belongs to the
// MetaMask Delegation Framework v1.3.0 registry.
func FrameworkName(addr core.Address) (string, bool) {
	name, ok := frameworkByAddr[addr]
	return name, ok
}

// IsFrameworkContract reports whether addr is a listed MetaMask Delegation Framework v1.3.0 contract.
func IsFrameworkContract(addr core.Address) bool {
	_, ok := frameworkByAddr[addr]
	return ok
}

// FrameworkExclusionAddresses returns all framework contract addresses for
// Layer 2A vault exclusion lists.
func FrameworkExclusionAddresses() []core.Address {
	out := make([]core.Address, 0, len(frameworkContracts))
	for _, c := range frameworkContracts {
		out = append(out, c.Address)
	}
	return out
}
