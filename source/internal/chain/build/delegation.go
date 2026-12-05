package build

import (
	"bytes"
	"encoding/binary"
	"errors"
	"math/big"
	"slices"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// MaxRecipients bounds the number of recipients allowed in a single grant.
const MaxRecipients = 20

var (
	// ErrInvalidGrant indicates invalid grant parameters or limits.
	ErrInvalidGrant = errors.New("build: invalid grant")
	// ErrInvalidRedemption indicates a payment or delegation mismatch on redemption.
	ErrInvalidRedemption = errors.New("build: invalid redemption")

	// RootAuthority marks a delegation granted directly by the delegator (0xff..ff).
	RootAuthority = [32]byte{
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
		0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff,
	}

	// AllowancePeriod is uint256 max (2^256 - 1), used by MetaMask ERC-7715
	// allowance grants so the initial period never expires before TimestampEnforcer.
	AllowancePeriod = func() core.Units {
		maxU256 := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
		u, err := core.UnitsFromBigInt(maxU256)
		if err != nil {
			panic("build: allowance period: " + err.Error())
		}
		return u
	}()

	// SelectorRedeem is keccak256("redeemDelegations(bytes[],bytes32[],bytes[])")[:4].
	SelectorRedeem = [4]byte{0xce, 0xf6, 0xd2, 0x09}

	// SelectorDisable is keccak256("disableDelegation((address,address,bytes32,(address,bytes,bytes)[],uint256,bytes))")[:4].
	SelectorDisable = [4]byte{0x49, 0x93, 0x40, 0x47}

	caveatTypeHash     = keccak256Hash([]byte("Caveat(address enforcer,bytes terms)"))
	delegationTypeHash = keccak256Hash([]byte("Delegation(address delegate,address delegator,bytes32 authority,Caveat[] caveats,uint256 salt)Caveat(address enforcer,bytes terms)"))
	domainTypeHash     = keccak256Hash([]byte("EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"))
	domainNameHash     = keccak256Hash([]byte("DelegationManager"))
	domainVersionHash  = keccak256Hash([]byte("1"))
)

// Caveat is one MetaMask Delegation Framework v1.3.0 caveat entry.
type Caveat struct {
	Enforcer core.Address
	Terms    []byte
	Args     []byte
}

// Delegation is the MetaMask Delegation Framework v1.3.0 Delegation struct.
type Delegation struct {
	Delegate  core.Address
	Delegator core.Address
	Authority [32]byte
	Caveats   []Caveat
	Salt      core.Units
	Signature []byte
}

// Grant defines a user-approved delegated payment policy mapped onto MetaMask
// Delegation Framework v1.3.0 caveats (DT-36 / DT-39).
type Grant struct {
	Owner         core.Address
	Session       core.Address
	Token         core.Address // zero address for native ETH
	Recipients    []core.Address
	Total         core.Units
	PerPayment    core.Units
	PeriodAmount  core.Units
	PeriodSeconds uint64
	Start         uint64
	Expiry        uint64
	Nonce         *core.Units
	Salt          *core.Units
	// X402 marks an x402 budget grant (DA-51): a periodic ERC-20 allowance with no
	// recipient caveat. It is spent only through per-payment redelegations
	// (X402Payment), never redeemed directly, so Recipients stays empty.
	X402 bool `json:"X402,omitempty"`
}

func (g Grant) native() bool { return g.Token.IsZero() }

// Check validates a Grant's recipients, timestamps, and allowance/periodic shape.
func (g Grant) Check() error {
	if g.X402 {
		return g.checkX402()
	}
	switch {
	case g.Owner.IsZero() || g.Session.IsZero() || g.Owner == g.Session:
		return ErrInvalidGrant
	case len(g.Recipients) == 0 || len(g.Recipients) > MaxRecipients:
		return ErrInvalidGrant
	case !g.native() && len(g.Recipients) != 1:
		return ErrInvalidGrant
	case g.Start == 0 || g.Start >= g.Expiry || g.Expiry >= ^uint64(0):
		return ErrInvalidGrant
	}
	for i, r := range g.Recipients {
		if r.IsZero() || r == g.Owner || r == g.Session || slices.Contains(g.Recipients[:i], r) {
			return ErrInvalidGrant
		}
	}
	if g.PeriodSeconds == 0 {
		if g.Total.IsZero() || !g.PeriodAmount.IsZero() {
			return ErrInvalidGrant
		}
		if !g.PerPayment.IsZero() && (!g.native() || g.PerPayment.Cmp(g.Total) > 0) {
			return ErrInvalidGrant
		}
		return nil
	}
	if g.PeriodAmount.IsZero() || !g.Total.IsZero() || !g.PerPayment.IsZero() || len(g.Recipients) != 1 {
		return ErrInvalidGrant
	}
	return nil
}

func (g Grant) checkX402() error {
	switch {
	case g.Owner.IsZero() || g.Session.IsZero() || g.Owner == g.Session:
		return ErrInvalidGrant
	case g.native() || len(g.Recipients) != 0:
		return ErrInvalidGrant
	case g.Start == 0 || g.Start >= g.Expiry || g.Expiry >= ^uint64(0):
		return ErrInvalidGrant
	case g.PeriodSeconds == 0 || g.PeriodAmount.IsZero() || !g.Total.IsZero() || !g.PerPayment.IsZero():
		return ErrInvalidGrant
	}
	return nil
}

// Caveats builds the exact ordered MetaMask Delegation Framework v1.3.0 caveats
// matching MetaMask's ERC-7715 permission snap layout.
func (g Grant) Caveats() ([]Caveat, error) {
	if err := g.Check(); err != nil {
		return nil, err
	}
	if g.Nonce == nil {
		return nil, ErrInvalidGrant
	}

	var cs []Caveat
	add := func(name string, terms []byte) {
		cs = append(cs, Caveat{
			Enforcer: registry.FrameworkAddress(name),
			Terms:    terms,
			Args:     []byte{},
		})
	}

	amount := g.Total
	period := abiUintWord(AllowancePeriod)
	if g.PeriodSeconds != 0 {
		amount = g.PeriodAmount
		period = abiUint64Word(g.PeriodSeconds)
	}
	terms := concatBytes(abiUintWord(amount), period, abiUint64Word(g.Start))
	if g.native() {
		add(registry.NativeTokenPeriodTransferEnforcer, terms)
		add(registry.ExactCalldataEnforcer, []byte{})
	} else {
		add(registry.ERC20PeriodTransferEnforcer, concatBytes(g.Token[:], terms))
		add(registry.ValueLteEnforcer, make([]byte, abiWord))
	}

	// TimestampEnforcer terms: uint128 afterThreshold (0) || uint128 beforeThreshold (Expiry).
	ts := make([]byte, 32)
	binary.BigEndian.PutUint64(ts[24:32], g.Expiry)
	add(registry.TimestampEnforcer, ts)

	if g.X402 {
		// No recipient caveat: each payment is bound by its own redelegation.
	} else if g.native() {
		targets := make([]byte, 0, 20*len(g.Recipients))
		for _, r := range g.Recipients {
			targets = append(targets, r[:]...)
		}
		add(registry.AllowedTargetsEnforcer, targets)
	} else {
		// AllowedCalldataEnforcer terms: uint256 offset (4) || bytes32 expected recipient word.
		add(registry.AllowedCalldataEnforcer, concatBytes(abiUint64Word(4), abiAddressWord(g.Recipients[0])))
	}

	add(registry.NonceEnforcer, abiUintWord(*g.Nonce))
	return cs, nil
}

// Delegation constructs the unsigned v1.3.0 Delegation struct for g.
func (g Grant) Delegation() (Delegation, error) {
	cs, err := g.Caveats()
	if err != nil {
		return Delegation{}, err
	}
	if g.Salt == nil {
		return Delegation{}, ErrInvalidGrant
	}
	return Delegation{
		Delegate:  g.Session,
		Delegator: g.Owner,
		Authority: RootAuthority,
		Caveats:   cs,
		Salt:      *g.Salt,
	}, nil
}

// Hash computes the EIP-712 struct hash of d matching DelegationManager.getDelegationHash.
func (d Delegation) Hash() [32]byte {
	packed := make([]byte, 0, 32*len(d.Caveats))
	for _, c := range d.Caveats {
		ch := keccak256Hash(caveatTypeHash[:], abiAddressWord(c.Enforcer), keccak256Bytes(c.Terms))
		packed = append(packed, ch[:]...)
	}
	return keccak256Hash(
		delegationTypeHash[:],
		abiAddressWord(d.Delegate),
		abiAddressWord(d.Delegator),
		d.Authority[:],
		keccak256Bytes(packed),
		abiUintWord(d.Salt),
	)
}

// SigningHash computes the EIP-712 digest signed by the owner under DelegationManager on chainID.
func (d Delegation) SigningHash(chainID core.ChainID) [32]byte {
	dm := registry.FrameworkAddress(registry.DelegationManager)
	domain := keccak256Hash(
		domainTypeHash[:],
		domainNameHash[:],
		domainVersionHash[:],
		abiUint64Word(uint64(chainID)),
		abiAddressWord(dm),
	)
	structHash := d.Hash()
	return keccak256Hash([]byte{0x19, 0x01}, domain[:], structHash[:])
}

func encodeCaveat(c Caveat) []byte {
	return abiEncodeTuple(
		[][]byte{abiAddressWord(c.Enforcer), nil, nil},
		[][]byte{nil, abiEncodeBytes(c.Terms), abiEncodeBytes(c.Args)},
	)
}

func encodeDelegation(d Delegation) []byte {
	cs := make([][]byte, len(d.Caveats))
	for i, c := range d.Caveats {
		cs[i] = encodeCaveat(c)
	}
	return abiEncodeTuple(
		[][]byte{
			abiAddressWord(d.Delegate),
			abiAddressWord(d.Delegator),
			d.Authority[:],
			nil,
			abiUintWord(d.Salt),
			nil,
		},
		[][]byte{
			nil,
			nil,
			nil,
			abiEncodeDynamicArray(cs),
			nil,
			abiEncodeBytes(d.Signature),
		},
	)
}

// PermissionContext returns canonical abi.encode(Delegation[]) for one delegation.
func PermissionContext(d Delegation) ([]byte, error) {
	return abiEncodeTuple([][]byte{nil}, [][]byte{abiEncodeDynamicArray([][]byte{encodeDelegation(d)})}), nil
}

// Redemption pairs one payment payload with its Grant and signed Delegation.
type Redemption struct {
	Grant      Grant
	Delegation Delegation
	Payment    chain.Payload
}

// Redeem builds a single-redemption redeemDelegations call from the session key
// to DelegationManager.
func Redeem(g Grant, d Delegation, pay chain.Payload) (chain.Payload, error) {
	return RedeemBatch([]Redemption{{Grant: g, Delegation: d, Payment: pay}})
}

// RedeemBatch wraps 1 to MaxBatch redemptions sharing a session key and chain
// into one atomic redeemDelegations(bytes[],bytes32[],bytes[]) call (DT-36 / DT-39).
func RedeemBatch(rs []Redemption) (chain.Payload, error) {
	if len(rs) == 0 || len(rs) > MaxBatch {
		return chain.Payload{}, ErrInvalidRedemption
	}
	chainID := rs[0].Payment.ChainID
	session := rs[0].Grant.Session
	if err := chainID.Validate(); err != nil || session.IsZero() {
		return chain.Payload{}, ErrInvalidRedemption
	}

	encCtxs := make([][]byte, len(rs))
	modes := make([][32]byte, len(rs)) // all zero = single default execution mode
	encExecs := make([][]byte, len(rs))

	for i, r := range rs {
		if r.Grant.Session != session || r.Payment.ChainID != chainID {
			return chain.Payload{}, ErrInvalidRedemption
		}
		ctxBytes, execBytes, err := buildOneRedemption(r.Grant, r.Delegation, r.Payment)
		if err != nil {
			return chain.Payload{}, err
		}
		encCtxs[i] = abiEncodeBytes(ctxBytes)
		encExecs[i] = abiEncodeBytes(execBytes)
	}

	args := abiEncodeTuple(
		[][]byte{nil, nil, nil},
		[][]byte{
			abiEncodeDynamicArray(encCtxs),
			abiEncodeBytes32Array(modes),
			abiEncodeDynamicArray(encExecs),
		},
	)
	data := concatBytes(SelectorRedeem[:], args)

	return chain.Payload{
		ChainID: chainID,
		From:    session,
		To:      registry.FrameworkAddress(registry.DelegationManager),
		Value:   core.ZeroUnits(),
		Data:    data,
	}, nil
}

func buildOneRedemption(g Grant, d Delegation, pay chain.Payload) ([]byte, []byte, error) {
	if err := g.Check(); err != nil {
		return nil, nil, ErrInvalidRedemption
	}
	if err := pay.ChainID.Validate(); err != nil {
		return nil, nil, ErrInvalidRedemption
	}
	if pay.From != g.Owner || d.Delegator != g.Owner || d.Delegate != g.Session || len(d.Signature) == 0 {
		return nil, nil, ErrInvalidRedemption
	}

	recipient := pay.To
	if !g.native() {
		if pay.To != g.Token || !pay.Value.IsZero() || len(pay.Data) != 68 ||
			!bytes.Equal(pay.Data[:4], registry.SelectorTransfer[:]) {
			return nil, nil, ErrInvalidRedemption
		}
		for _, b := range pay.Data[4:16] {
			if b != 0 {
				return nil, nil, ErrInvalidRedemption
			}
		}
		copy(recipient[:], pay.Data[16:36])
	} else {
		if len(pay.Data) != 0 || pay.Value.IsZero() {
			return nil, nil, ErrInvalidRedemption
		}
	}
	if !slices.Contains(g.Recipients, recipient) {
		return nil, nil, ErrInvalidRedemption
	}

	ctxBytes, err := PermissionContext(d)
	if err != nil {
		return nil, nil, err
	}
	// Single-mode ERC-7579 packed execution: target (20) || value (32) || callData.
	execBytes := concatBytes(pay.To[:], abiUintWord(pay.Value), pay.Data)
	return ctxBytes, execBytes, nil
}

// Disable builds the owner's call to DelegationManager.disableDelegation to
// permanently revoke a signed delegation on-chain.
func Disable(chainID core.ChainID, d Delegation) (chain.Payload, error) {
	if err := chainID.Validate(); err != nil || d.Delegator.IsZero() {
		return chain.Payload{}, ErrInvalidRedemption
	}
	args := abiEncodeTuple([][]byte{nil}, [][]byte{encodeDelegation(d)})
	data := concatBytes(SelectorDisable[:], args)
	return chain.Payload{
		ChainID: chainID,
		From:    d.Delegator,
		To:      registry.FrameworkAddress(registry.DelegationManager),
		Value:   core.ZeroUnits(),
		Data:    data,
	}, nil
}
