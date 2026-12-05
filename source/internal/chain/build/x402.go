package build

import (
	"bytes"
	"encoding/binary"
	"errors"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// ErrInvalidX402 reports invalid x402 payment parameters.
var ErrInvalidX402 = errors.New("build: invalid x402 payment")

// MaxX402Facilitators bounds how many facilitator addresses may redeem one payment.
const MaxX402Facilitators = 8

// AnyDelegate is the Delegation Framework's ANY_DELEGATE (address 0xa11). A leaf
// delegation to it can be redeemed by any caller that its caveats allow.
var AnyDelegate = core.Address{18: 0x0a, 19: 0x11}

// X402Payment is one x402 `exact` payment paid through an ERC-7710 redelegation
// (DA-51). The local delegate (Root.Delegate, the x402 grant's session key) makes an
// open redelegation of exactly one ERC-20 transfer of Amount to PayTo, before Expiry,
// that only the Facilitators can redeem (RedeemerEnforcer), as MetaMask's x402 buyer does.
type X402Payment struct {
	Grant        Grant          // the verified x402 budget grant
	Root         Delegation     // the owner's signed root delegation for Grant
	Facilitators []core.Address // ascending, no duplicates
	PayTo        core.Address
	Amount       core.Units
	Expiry       uint64
	Salt         core.Units
}

// TransferCalldata returns ERC-20 transfer(to, amount) calldata.
func TransferCalldata(to core.Address, amount core.Units) []byte {
	return concatBytes(registry.SelectorTransfer[:], abiAddressWord(to), abiUintWord(amount))
}

// Check validates p against its grant and root delegation.
func (p X402Payment) Check() error {
	g := p.Grant
	if !g.X402 || g.Check() != nil {
		return ErrInvalidX402
	}
	switch {
	case p.Root.Delegator != g.Owner || p.Root.Delegate != g.Session || p.Root.Authority != RootAuthority || len(p.Root.Signature) == 0:
		return ErrInvalidX402
	case len(p.Facilitators) == 0 || len(p.Facilitators) > MaxX402Facilitators:
		return ErrInvalidX402
	case p.PayTo.IsZero() || p.PayTo == g.Owner || p.PayTo == g.Session || p.PayTo == g.Token:
		return ErrInvalidX402
	case registry.IsReserved(p.PayTo) || registry.IsFrameworkContract(p.PayTo):
		return ErrInvalidX402
	case p.Amount.IsZero() || (g.PeriodAmount.Cmp(p.Amount) < 0):
		return ErrInvalidX402
	case p.Expiry == 0 || p.Expiry > g.Expiry:
		return ErrInvalidX402
	}
	for i, f := range p.Facilitators {
		if f.IsZero() || f == AnyDelegate || f == g.Owner || f == g.Session || registry.IsFrameworkContract(f) ||
			(i > 0 && bytes.Compare(p.Facilitators[i-1][:], f[:]) >= 0) {
			return ErrInvalidX402
		}
	}
	return nil
}

// RedelegationCaveats returns the caveats that bind the redelegation to exactly one
// transfer(PayTo, Amount) of the grant's token, with no ETH value, before Expiry, redeemed
// only by one of the Facilitators. RedeemerEnforcer terms are the packed addresses.
func (p X402Payment) RedelegationCaveats() []Caveat {
	ts := make([]byte, 32)
	binary.BigEndian.PutUint64(ts[24:32], p.Expiry)
	c := func(name string, terms []byte) Caveat {
		return Caveat{Enforcer: registry.FrameworkAddress(name), Terms: terms, Args: []byte{}}
	}
	return []Caveat{
		c(registry.AllowedTargetsEnforcer, p.Grant.Token[:]),
		c(registry.ValueLteEnforcer, make([]byte, abiWord)),
		c(registry.ExactCalldataEnforcer, TransferCalldata(p.PayTo, p.Amount)),
		c(registry.ERC20TransferAmountEnforcer, concatBytes(p.Grant.Token[:], abiUintWord(p.Amount))),
		c(registry.TimestampEnforcer, ts),
		c(registry.RedeemerEnforcer, bytes.Join(addressBytes(p.Facilitators), nil)),
	}
}

func addressBytes(as []core.Address) [][]byte {
	out := make([][]byte, len(as))
	for i := range as {
		out[i] = as[i][:]
	}
	return out
}

// Redelegation returns the unsigned open redelegation from the local delegate, chained
// under the root delegation. Its caveats limit who can redeem it to the Facilitators.
func (p X402Payment) Redelegation() (Delegation, error) {
	if err := p.Check(); err != nil {
		return Delegation{}, err
	}
	return Delegation{
		Delegate:  AnyDelegate,
		Delegator: p.Grant.Session,
		Authority: p.Root.Hash(),
		Caveats:   p.RedelegationCaveats(),
		Salt:      p.Salt,
	}, nil
}

// PermissionContextChain returns abi.encode(Delegation[]) for a delegation chain,
// leaf first, as DelegationManager.redeemDelegations expects.
func PermissionContextChain(chain ...Delegation) ([]byte, error) {
	if len(chain) == 0 {
		return nil, ErrInvalidX402
	}
	encoded := make([][]byte, len(chain))
	for i, d := range chain {
		if len(d.Signature) == 0 {
			return nil, ErrInvalidX402
		}
		encoded[i] = encodeDelegation(d)
	}
	return abiEncodeTuple([][]byte{nil}, [][]byte{abiEncodeDynamicArray(encoded)}), nil
}

// X402Execution returns the single-mode ERC-7579 execution the facilitator redeems:
// token (20) || value 0 (32) || transfer(PayTo, Amount).
func (p X402Payment) X402Execution() []byte {
	return concatBytes(p.Grant.Token[:], abiUintWord(core.ZeroUnits()), TransferCalldata(p.PayTo, p.Amount))
}

// RedeemX402 builds the facilitator's redeemDelegations call for one signed chain.
func RedeemX402(chainID core.ChainID, facilitator core.Address, permissionContext, execution []byte) ([]byte, error) {
	if err := chainID.Validate(); err != nil || facilitator.IsZero() || len(permissionContext) == 0 {
		return nil, ErrInvalidX402
	}
	args := abiEncodeTuple(
		[][]byte{nil, nil, nil},
		[][]byte{
			abiEncodeDynamicArray([][]byte{abiEncodeBytes(permissionContext)}),
			abiEncodeBytes32Array([][32]byte{{}}),
			abiEncodeDynamicArray([][]byte{abiEncodeBytes(execution)}),
		},
	)
	return concatBytes(SelectorRedeem[:], args), nil
}
