package grants

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/permission"
)

var (
	// DelegationManager.disabledDelegations(bytes32)
	selDisabledDelegations = []byte{0x2d, 0x40, 0xd0, 0x52}
	// NonceEnforcer.currentNonce(address,address)
	selCurrentNonce = []byte{0x2b, 0xd4, 0xed, 0x21}
	// NativeTokenPeriodTransferEnforcer / ERC20PeriodTransferEnforcer:
	// getAvailableAmount(bytes32 delegationHash, address delegationManager, bytes terms)
	selGetAvailableAmount = []byte{0x6a, 0x98, 0x43, 0xf6}
)

// OnchainState holds the header-verified on-chain status of a verified grant at
// a single pinned canonical block.
type OnchainState struct {
	Head         read.Head
	SmartAccount bool
	Disabled     bool
	NonceMatches bool
	CurrentNonce core.Units
	Available    core.Units
	HasAvailable bool
	CheckedAt    time.Time
}

// Active reports whether the grant is currently usable on-chain: owner runs
// EIP7702StatelessDeleGator, delegation is not disabled, owner nonce matches,
// and available amount was readable.
func (s OnchainState) Active() bool {
	return s.SmartAccount && !s.Disabled && s.NonceMatches && s.HasAvailable
}

// inactiveReason names the first check that makes the grant inactive.
func (s OnchainState) inactiveReason() string {
	switch {
	case !s.SmartAccount:
		return "owner is not an EIP-7702 smart account on this network"
	case s.Disabled:
		return "delegation disabled"
	case !s.NonceMatches:
		return "owner delegation nonce changed"
	case !s.HasAvailable:
		return "available amount unreadable"
	}
	return "active"
}

// ReadGrantState queries the pinned on-chain state of a single VerifiedGrant.
func ReadGrantState(ctx context.Context, reader *read.Reader, vg VerifiedGrant, clock func() time.Time) (OnchainState, error) {
	states, err := ReadGrantsState(ctx, reader, vg.Grant.Owner, []VerifiedGrant{vg}, clock)
	if err != nil {
		return OnchainState{}, err
	}
	return states[0], nil
}

// ReadGrantsState queries the pinned on-chain state of one or more grants
// belonging to owner inside a single header-verified ReadPass.
func ReadGrantsState(
	ctx context.Context,
	reader *read.Reader,
	owner core.Address,
	vgs []VerifiedGrant,
	clock func() time.Time,
) ([]OnchainState, error) {
	if reader == nil {
		return nil, errors.New("grants: missing chain reader")
	}
	if owner.IsZero() {
		return nil, fmt.Errorf("%w: zero owner", ErrInvalidGrant)
	}
	if clock == nil {
		clock = time.Now
	}
	var x402Grant *build.Grant
	for i, vg := range vgs {
		if vg.Grant.Owner != owner || vg.ChainID != reader.ChainID() {
			return nil, fmt.Errorf("%w: grant %d owner or chain mismatch", ErrInvalidGrant, i)
		}
		if vg.Grant.X402 {
			reg, err := registry.Load(vg.ChainID)
			if err != nil {
				return nil, err
			}
			if err := vg.validate(reg); err != nil {
				return nil, fmt.Errorf("grant %d: %w", i, err)
			}
			x402Grant = &vgs[i].Grant
		}
	}

	dm := registry.FrameworkAddress(registry.DelegationManager)
	nonceEnf := registry.FrameworkAddress(registry.NonceEnforcer)
	nativePeriodEnf := registry.FrameworkAddress(registry.NativeTokenPeriodTransferEnforcer)
	erc20PeriodEnf := registry.FrameworkAddress(registry.ERC20PeriodTransferEnforcer)

	states := make([]OnchainState, len(vgs))
	head, err := reader.RunPass(ctx, func(ctx context.Context, pass *read.ReadPass) error {
		ownerCode, err := pass.Code(ctx, owner)
		if err != nil {
			return err
		}
		smart := IsSmartAccount(ownerCode)
		if x402Grant != nil {
			if err := checkFrameworkCode(ctx, pass, reader.ChainID(), *x402Grant); err != nil {
				return err
			}
		}

		nonceCall := slices.Concat(selCurrentNonce, padAddress(dm), padAddress(owner))
		nonceRaw, err := pass.CallContract(ctx, nonceEnf, nonceCall)
		if err != nil {
			return err
		}
		if len(nonceRaw) != 32 {
			return read.ErrBadResponse
		}
		curNonce, err := core.UnitsFromBigInt(new(big.Int).SetBytes(nonceRaw))
		if err != nil {
			return read.ErrBadResponse
		}

		for i, vg := range vgs {
			st := OnchainState{
				SmartAccount: smart,
				CurrentNonce: curNonce,
				NonceMatches: vg.Grant.Nonce != nil && curNonce == *vg.Grant.Nonce,
			}

			disCall := slices.Concat(selDisabledDelegations, vg.DelegationHash[:])
			disRaw, err := pass.CallContract(ctx, dm, disCall)
			if err != nil {
				return err
			}
			if len(disRaw) != 32 {
				return read.ErrBadResponse
			}
			st.Disabled = disRaw[31] != 0

			for _, c := range vg.Delegation.Caveats {
				if c.Enforcer != nativePeriodEnf && c.Enforcer != erc20PeriodEnf {
					continue
				}
				availCall := encodeGetAvailableAmount(vg.DelegationHash, dm, c.Terms)
				availRaw, err := pass.CallContract(ctx, c.Enforcer, availCall)
				if err != nil {
					return err
				}
				if len(availRaw) < 32 {
					return read.ErrBadResponse
				}
				avail, err := core.UnitsFromBigInt(new(big.Int).SetBytes(availRaw[:32]))
				if err != nil {
					return read.ErrBadResponse
				}
				st.Available = avail
				st.HasAvailable = true
				break
			}
			states[i] = st
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	checkedAt := clock()
	for i := range states {
		states[i].Head = head
		states[i].CheckedAt = checkedAt
	}
	return states, nil
}

func checkFrameworkCode(ctx context.Context, pass *read.ReadPass, chainID core.ChainID, g build.Grant) error {
	addresses := []core.Address{
		registry.FrameworkAddress(registry.DelegationManager),
		registry.FrameworkAddress(registry.EIP7702StatelessDeleGator),
	}
	addresses = append(addresses, ExpectedEnforcers(g)...)
	if g.X402 {
		for _, caveat := range (build.X402Payment{Grant: g}).RedelegationCaveats() {
			if !slices.Contains(addresses, caveat.Enforcer) {
				addresses = append(addresses, caveat.Enforcer)
			}
		}
	}
	for _, addr := range addresses {
		code, err := pass.Code(ctx, addr)
		if err != nil {
			return err
		}
		if !registry.MatchesFrameworkCode(chainID, addr, code) {
			name, _ := registry.FrameworkName(addr)
			return fmt.Errorf("%w: %s", ErrFrameworkCode, name)
		}
	}
	return nil
}

// ToPermissionGrant converts a VerifiedGrant and its freshly verified
// OnchainState (plus optional Go-tracked allowance remaining bound) into a
// permission.Grant for Layer 6 permission.Evaluate(permission.Delegated, ...).
func ToPermissionGrant(vg VerifiedGrant, st OnchainState, effectiveRemaining core.Units) permission.Grant {
	g := vg.Grant
	perPay := g.PerPayment
	if perPay.IsZero() {
		if g.PeriodSeconds != 0 {
			perPay = g.PeriodAmount
		} else {
			perPay = g.Total
		}
	}
	return permission.Grant{
		ID:             vg.ID,
		Active:         st.Active(),
		Onchain:        st.SmartAccount && st.HasAvailable,
		Account:        g.Owner,
		ChainID:        vg.ChainID,
		Asset:          vg.Asset,
		Token:          g.Token,
		SessionSigner:  g.Session,
		Recipients:     slices.Clone(g.Recipients),
		PerPayment:     perPay,
		PerTransaction: perPay,
		Remaining:      effectiveRemaining,
		Start:          time.Unix(int64(g.Start), 0).UTC(),
		Expiry:         time.Unix(int64(g.Expiry), 0).UTC(),
		CheckedAt:      st.CheckedAt,
		BlockNumber:    st.Head.Number,
	}
}

func padAddress(a core.Address) []byte {
	out := make([]byte, 32)
	copy(out[12:32], a[:])
	return out
}

func encodeGetAvailableAmount(delHash [32]byte, dm core.Address, terms []byte) []byte {
	offset := make([]byte, 32)
	offset[31] = 0x60 // 3 static words before dynamic bytes
	lenWord := make([]byte, 32)
	binary.BigEndian.PutUint64(lenWord[24:32], uint64(len(terms)))
	pad := (32 - len(terms)%32) % 32
	return slices.Concat(
		selGetAvailableAmount,
		delHash[:],
		padAddress(dm),
		offset,
		lenWord,
		terms,
		make([]byte, pad),
	)
}
