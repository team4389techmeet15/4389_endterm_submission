package decode

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/big"
	"slices"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

const (
	maxCaveats            = 16
	maxContextDelegations = 4
)

var (
	// SelectorRedeem is redeemDelegations(bytes[],bytes32[],bytes[]).
	SelectorRedeem = [4]byte{0xce, 0xf6, 0xd2, 0x09}

	// SelectorDisable is disableDelegation((address,address,bytes32,(address,bytes,bytes)[],uint256,bytes)).
	SelectorDisable = [4]byte{0x49, 0x93, 0x40, 0x47}
)

// Caveat is a decoded MetaMask Delegation Framework v1.3.0 caveat.
type Caveat struct {
	Enforcer core.Address
	Terms    []byte
	Args     []byte
}

// Delegation is a decoded MetaMask Delegation Framework v1.3.0 Delegation struct.
type Delegation struct {
	Delegate  core.Address
	Delegator core.Address
	Authority [32]byte
	Caveats   []Caveat
	Salt      core.Units
	Signature []byte
}

// MatchesX402Budget checks that d is an ERC-20 periodic root delegation without a
// payee caveat and that its on-chain amount, period and expiry match the display.
func (d Delegation) MatchesX402Budget(amount core.Units, period, expiry uint64) bool {
	if d.Delegate.IsZero() || d.Delegate == d.Delegator || len(d.Caveats) != 4 ||
		!bytes.Equal(d.Authority[:], bytes.Repeat([]byte{0xff}, wordSize)) {
		return false
	}
	for i, name := range [...]string{registry.ERC20PeriodTransferEnforcer, registry.ValueLteEnforcer, registry.TimestampEnforcer, registry.NonceEnforcer} {
		c := d.Caveats[i]
		if c.Enforcer != registry.FrameworkAddress(name) || len(c.Args) != 0 {
			return false
		}
	}
	spend, value, timestamp, nonce := d.Caveats[0].Terms, d.Caveats[1].Terms, d.Caveats[2].Terms, d.Caveats[3].Terms
	if len(spend) != 20+3*wordSize || !bytes.Equal(value, make([]byte, wordSize)) ||
		len(timestamp) != wordSize || len(nonce) != wordSize {
		return false
	}
	token := core.Address(spend[:20])
	periodWord, periodOK := u64(spend[52:84])
	start, startOK := u64(spend[84:116])
	expiryWord, expiryOK := u64(timestamp)
	return !token.IsZero() && token != d.Delegate && token != d.Delegator &&
		amount.BigInt().Cmp(new(big.Int).SetBytes(spend[20:52])) == 0 &&
		periodOK && periodWord == period && startOK && start > 0 && start < expiry && expiryOK && expiryWord == expiry
}

// Redemption is one decoded entry from redeemDelegations in single-default mode.
type Redemption struct {
	Delegations []Delegation
	Target      core.Address
	Value       core.Units
	Data        []byte
}

// Expected describes the intended ETH or ERC-20 transfer authorized by a redemption.
type Expected struct {
	Native    bool
	Token     core.Address
	Recipient core.Address
	Amount    core.Units
}

func malformed(what string) error { return fmt.Errorf("%w: %s", ErrMalformed, what) }

type abiReader struct{ b []byte }

func (r abiReader) word(at int) ([]byte, error) {
	if at < 0 || at+wordSize > len(r.b) {
		return nil, malformed("short")
	}
	return r.b[at : at+wordSize], nil
}

func (r abiReader) small(at int) (int, error) {
	w, err := r.word(at)
	if err != nil {
		return 0, err
	}
	v := new(big.Int).SetBytes(w)
	if !v.IsInt64() || v.Int64() > int64(len(r.b)) {
		return 0, malformed("length or offset past end")
	}
	return int(v.Int64()), nil
}

func (r abiReader) address(at int) (core.Address, error) {
	w, err := r.word(at)
	if err != nil {
		return core.Address{}, err
	}
	return addressWord(w)
}

func (r abiReader) bytesAt(at int) ([]byte, error) {
	n, err := r.small(at)
	if err != nil {
		return nil, err
	}
	if at+wordSize+n > len(r.b) {
		return nil, malformed("bytes past end")
	}
	return slices.Clone(r.b[at+wordSize : at+wordSize+n]), nil
}

func (r abiReader) array(at int, maxN int) ([]int, error) {
	n, err := r.small(at)
	if err != nil {
		return nil, err
	}
	if n > maxN {
		return nil, malformed("too many elements")
	}
	base := at + wordSize
	starts := make([]int, n)
	for i := range starts {
		off, err := r.small(base + i*wordSize)
		if err != nil {
			return nil, err
		}
		starts[i] = base + off
	}
	return starts, nil
}

// Re-encoder used strictly by decode to reject any non-canonical ABI representation.

func encUnits(u core.Units) []byte {
	w := make([]byte, wordSize)
	u.BigInt().FillBytes(w)
	return w
}

func encInt(v int) []byte {
	w := make([]byte, wordSize)
	binary.BigEndian.PutUint64(w[wordSize-8:], uint64(v))
	return w
}

func encAddress(a core.Address) []byte {
	w := make([]byte, wordSize)
	copy(w[wordSize-20:], a[:])
	return w
}

func encBytes(b []byte) []byte {
	pad := (wordSize - len(b)%wordSize) % wordSize
	return slices.Concat(encInt(len(b)), b, make([]byte, pad))
}

func encTuple(heads [][]byte, tails [][]byte) []byte {
	var head, tail []byte
	size := wordSize * len(heads)
	for i, h := range heads {
		if tails[i] == nil {
			head = append(head, h...)
			continue
		}
		head = append(head, encInt(size+len(tail))...)
		tail = append(tail, tails[i]...)
	}
	return append(head, tail...)
}

func encArray(elems [][]byte) []byte {
	heads := make([][]byte, len(elems))
	return append(encInt(len(elems)), encTuple(heads, elems)...)
}

func encCaveat(c Caveat) []byte {
	return encTuple(
		[][]byte{encAddress(c.Enforcer), nil, nil},
		[][]byte{nil, encBytes(c.Terms), encBytes(c.Args)},
	)
}

func encDelegation(d Delegation) []byte {
	cs := make([][]byte, len(d.Caveats))
	for i, c := range d.Caveats {
		cs[i] = encCaveat(c)
	}
	return encTuple(
		[][]byte{encAddress(d.Delegate), encAddress(d.Delegator), d.Authority[:], nil, encUnits(d.Salt), nil},
		[][]byte{nil, nil, nil, encArray(cs), nil, encBytes(d.Signature)},
	)
}

func encContext(ds []Delegation) []byte {
	es := make([][]byte, len(ds))
	for i, d := range ds {
		es[i] = encDelegation(d)
	}
	return encTuple([][]byte{nil}, [][]byte{encArray(es)})
}

func readDelegation(r abiReader, at int) (Delegation, error) {
	var d Delegation
	var err error
	if d.Delegate, err = r.address(at); err != nil {
		return d, err
	}
	if d.Delegator, err = r.address(at + wordSize); err != nil {
		return d, err
	}
	w, err := r.word(at + 2*wordSize)
	if err != nil {
		return d, err
	}
	copy(d.Authority[:], w)
	cavOff, err := r.small(at + 3*wordSize)
	if err != nil {
		return d, err
	}
	if w, err = r.word(at + 4*wordSize); err != nil {
		return d, err
	}
	if d.Salt, err = core.UnitsFromBigInt(new(big.Int).SetBytes(w)); err != nil {
		return d, malformed("salt overflow")
	}
	sigOff, err := r.small(at + 5*wordSize)
	if err != nil {
		return d, err
	}
	if d.Signature, err = r.bytesAt(at + sigOff); err != nil {
		return d, err
	}
	starts, err := r.array(at+cavOff, maxCaveats)
	if err != nil {
		return d, err
	}
	for _, s := range starts {
		var c Caveat
		if c.Enforcer, err = r.address(s); err != nil {
			return d, err
		}
		tOff, err := r.small(s + wordSize)
		if err != nil {
			return d, err
		}
		aOff, err := r.small(s + 2*wordSize)
		if err != nil {
			return d, err
		}
		if c.Terms, err = r.bytesAt(s + tOff); err != nil {
			return d, err
		}
		if c.Args, err = r.bytesAt(s + aOff); err != nil {
			return d, err
		}
		d.Caveats = append(d.Caveats, c)
	}
	return d, nil
}

// PermissionContext decodes abi.encode(Delegation[]) with strict byte-exact
// canonical re-encode verification.
func PermissionContext(b []byte) ([]Delegation, error) {
	r := abiReader{b}
	off, err := r.small(0)
	if err != nil {
		return nil, err
	}
	starts, err := r.array(off, maxContextDelegations)
	if err != nil {
		return nil, err
	}
	ds := make([]Delegation, 0, len(starts))
	for _, s := range starts {
		d, err := readDelegation(r, s)
		if err != nil {
			return nil, err
		}
		ds = append(ds, d)
	}
	if !bytes.Equal(encContext(ds), b) {
		return nil, malformed("permission context is not in canonical ABI encoding")
	}
	return ds, nil
}

// Redeem decodes a redeemDelegations call containing strictly one redemption
// in single-default mode.
func Redeem(data []byte) (Redemption, error) {
	reds, err := RedeemAll(data)
	if err != nil {
		return Redemption{}, err
	}
	if len(reds) != 1 {
		return Redemption{}, malformed("expected exactly one redemption")
	}
	return reds[0], nil
}

// RedeemAll decodes a redeemDelegations(bytes[],bytes32[],bytes[]) call with 1
// to 10 redemptions (DT-36 / DT-39), verifying equal array lengths, zero single-default
// modes, packed execution decoding, and exact canonical ABI re-encoding equality.
func RedeemAll(data []byte) ([]Redemption, error) {
	if len(data) < 4 || [4]byte(data[:4]) != SelectorRedeem {
		return nil, malformed("not redeemDelegations")
	}
	r := abiReader{data[4:]}
	var ctxs, modes, execs [][]byte
	for i, out := range []*[][]byte{&ctxs, &modes, &execs} {
		off, err := r.small(i * wordSize)
		if err != nil {
			return nil, err
		}
		n, err := r.small(off)
		if err != nil {
			return nil, err
		}
		if n < 1 || n > MaxBatch || (i > 0 && n != len(ctxs)) {
			return nil, malformed("1 to 10 redemptions with matching modes and executions required")
		}
		if i == 1 {
			for j := range n {
				w, err := r.word(off + wordSize + j*wordSize)
				if err != nil {
					return nil, err
				}
				*out = append(*out, w)
			}
			continue
		}
		starts, err := r.array(off, MaxBatch)
		if err != nil {
			return nil, err
		}
		for _, s := range starts {
			b, err := r.bytesAt(s)
			if err != nil {
				return nil, err
			}
			*out = append(*out, b)
		}
	}

	reds := make([]Redemption, len(ctxs))
	encCtxs, encExecs := make([][]byte, len(ctxs)), make([][]byte, len(ctxs))
	zeroMode := make([]byte, wordSize)

	for i := range ctxs {
		if !bytes.Equal(modes[i], zeroMode) {
			return nil, malformed("mode is not single default")
		}
		ds, err := PermissionContext(ctxs[i])
		if err != nil {
			return nil, err
		}
		exec := execs[i]
		if len(exec) < 20+wordSize {
			return nil, malformed("short packed execution")
		}
		var target core.Address
		copy(target[:], exec[:20])
		val, err := core.UnitsFromBigInt(new(big.Int).SetBytes(exec[20 : 20+wordSize]))
		if err != nil {
			return nil, malformed("execution value overflow")
		}
		reds[i] = Redemption{
			Delegations: ds,
			Target:      target,
			Value:       val,
			Data:        slices.Clone(exec[20+wordSize:]),
		}
		encCtxs[i] = encBytes(ctxs[i])
		encExecs[i] = encBytes(exec)
	}

	want := slices.Concat(
		SelectorRedeem[:],
		encTuple(
			[][]byte{nil, nil, nil},
			[][]byte{
				encArray(encCtxs),
				slices.Concat(append([][]byte{encInt(len(modes))}, modes...)...),
				encArray(encExecs),
			},
		),
	)
	if !bytes.Equal(want, data) {
		return nil, malformed("redeemDelegations is not in canonical ABI encoding")
	}
	return reds, nil
}

// CompareRedemption lists every difference between a decoded redemption and the
// stored owner-signed delegation plus expected ETH or ERC-20 payment.
func CompareRedemption(red Redemption, stored Delegation, want Expected) []string {
	if len(red.Delegations) != 1 {
		return []string{"delegation_count"}
	}
	d := red.Delegations[0]
	var diff []string
	if d.Delegate != stored.Delegate || d.Delegator != stored.Delegator || d.Authority != stored.Authority ||
		d.Salt != stored.Salt || !bytes.Equal(d.Signature, stored.Signature) || len(d.Caveats) != len(stored.Caveats) {
		diff = append(diff, "delegation")
	} else {
		for i, c := range d.Caveats {
			s := stored.Caveats[i]
			if c.Enforcer != s.Enforcer || !bytes.Equal(c.Terms, s.Terms) {
				diff = append(diff, "caveat_terms")
			} else if len(c.Args) != 0 {
				diff = append(diff, "caveat_args")
			}
		}
	}

	if want.Native {
		if red.Target != want.Recipient {
			diff = append(diff, "recipient")
		}
		if red.Value != want.Amount {
			diff = append(diff, "amount")
		}
		if len(red.Data) != 0 {
			diff = append(diff, "data")
		}
		return diff
	}

	if red.Target != want.Token {
		diff = append(diff, "token")
	}
	if !red.Value.IsZero() {
		diff = append(diff, "value")
	}
	recipient, amount, err := Transfer(red.Data)
	if err != nil {
		return append(diff, "data")
	}
	if recipient != want.Recipient {
		diff = append(diff, "recipient")
	}
	if amount != want.Amount {
		diff = append(diff, "amount")
	}
	return diff
}

// Disable decodes a DelegationManager.disableDelegation call with strict
// canonical ABI re-encode verification.
func Disable(data []byte) (Delegation, error) {
	if len(data) < 4 || [4]byte(data[:4]) != SelectorDisable {
		return Delegation{}, malformed("not disableDelegation")
	}
	r := abiReader{data[4:]}
	off, err := r.small(0)
	if err != nil {
		return Delegation{}, err
	}
	d, err := readDelegation(r, off)
	if err != nil {
		return Delegation{}, err
	}
	want := slices.Concat(SelectorDisable[:], encTuple([][]byte{nil}, [][]byte{encDelegation(d)}))
	if !bytes.Equal(want, data) {
		return Delegation{}, malformed("disableDelegation is not in canonical ABI encoding")
	}
	return d, nil
}
