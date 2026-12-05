package build_test

import (
	"bytes"
	"encoding/hex"
	"math/big"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/decode"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func unitsPtr(u core.Units) *core.Units { return &u }

func milliETH(m uint64) core.Units {
	v := new(big.Int).Mul(new(big.Int).SetUint64(m), big.NewInt(1_000_000_000_000_000))
	u, _ := core.UnitsFromBigInt(v)
	return u
}

func vectorGrants(t *testing.T) []build.Grant {
	t.Helper()
	owner := mustAddr(t, "0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc")
	session := mustAddr(t, "0x14dC79964da2C08b23698B3D3cc7Ca32193d9955")
	alexK := mustAddr(t, "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")
	alexM := mustAddr(t, "0xa0Ee7A142d267C1f36714E4a8F75612F20a79720")
	usdc := mustAddr(t, "0x5F3771a46759Bb016b8Fb96103D9583f2646d996")

	base := build.Grant{
		Owner:   owner,
		Session: session,
		Start:   1_900_000_000,
		Expiry:  2_000_000_000,
		Nonce:   unitsPtr(core.UnitsFromUint64(0)),
		Salt:    unitsPtr(core.UnitsFromUint64(7)),
	}

	ethAllow := base
	ethAllow.Recipients = []core.Address{alexK, alexM}
	ethAllow.Total = milliETH(500)
	ethAllow.PerPayment = milliETH(100)

	tokAllow := base
	tokAllow.Token = usdc
	tokAllow.Recipients = []core.Address{alexM}
	tokAllow.Total = core.UnitsFromUint64(30_000_000)
	tokAllow.Nonce = unitsPtr(core.UnitsFromUint64(3))

	ethSched := base
	ethSched.Recipients = []core.Address{alexK}
	ethSched.PeriodAmount = milliETH(50)
	ethSched.PeriodSeconds = 7 * 24 * 3600

	tokSched := ethSched
	tokSched.Token = usdc
	tokSched.PeriodAmount = core.UnitsFromUint64(5_000_000)

	return []build.Grant{ethAllow, tokAllow, ethSched, tokSched}
}

func signedGrant(t *testing.T, g build.Grant) build.Delegation {
	t.Helper()
	d, err := g.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	d.Signature = bytes.Repeat([]byte{1}, 65)
	return d
}

// Golden EIP-712 hashes verified against MetaMask DelegationManager v1.3.0.
const (
	vecHash0   = "0xbb1d92d23b8253da7afbc54c52b665405ac5be56b10fe4728e119356d23c045b"
	vecHash1   = "0x81662f5a4b2495ea8aaeb60b0f8aa163f1d78a17ce1e4992e10ecfa228bfb94c"
	vecHash2   = "0xa854adb890eca8e38c2018639f5bca544f2af9f75bf30acf87a4130f5bd22892"
	vecHash3   = "0x6916ac4a87abc8aae0024dd9e53de4736269583edbced8a562d155f8d28c4cb7"
	vecSigning = "0xd1a09af7d49b8bfd1a354a07ace6ff1fe4e63a87efc7e6669ae27b51233d37e2"
)

func TestDelegationHashAndSigningHashMatchV130Manager(t *testing.T) {
	wants := []string{vecHash0, vecHash1, vecHash2, vecHash3}
	gs := vectorGrants(t)
	for i, g := range gs {
		d, err := g.Delegation()
		if err != nil {
			t.Fatalf("grant %d: %v", i, err)
		}
		h := d.Hash()
		if got := "0x" + hex.EncodeToString(h[:]); got != wants[i] {
			t.Errorf("grant %d Hash = %s, want %s", i, got, wants[i])
		}
	}
	d0, _ := gs[0].Delegation()
	sh := d0.SigningHash(core.Anvil)
	if got := "0x" + hex.EncodeToString(sh[:]); got != vecSigning {
		t.Fatalf("SigningHash(31337) = %s, want %s", got, vecSigning)
	}
}

func TestGrantCaveatsOrderAndTerms(t *testing.T) {
	gs := vectorGrants(t)
	wantNative := []string{
		registry.NativeTokenPeriodTransferEnforcer,
		registry.ExactCalldataEnforcer,
		registry.TimestampEnforcer,
		registry.AllowedTargetsEnforcer,
		registry.NonceEnforcer,
	}
	wantToken := []string{
		registry.ERC20PeriodTransferEnforcer,
		registry.ValueLteEnforcer,
		registry.TimestampEnforcer,
		registry.AllowedCalldataEnforcer,
		registry.NonceEnforcer,
	}
	for i, g := range gs {
		cs, err := g.Caveats()
		if err != nil {
			t.Fatalf("grant %d: %v", i, err)
		}
		var gotNames []string
		for _, c := range cs {
			name, ok := registry.FrameworkName(c.Enforcer)
			if !ok {
				t.Fatalf("unknown enforcer %s", c.Enforcer)
			}
			gotNames = append(gotNames, name)
		}
		want := wantNative
		if i%2 == 1 {
			want = wantToken
		}
		if !slices.Equal(gotNames, want) {
			t.Errorf("grant %d caveats = %v, want %v", i, gotNames, want)
		}
	}
}

func TestGrantRefusals(t *testing.T) {
	gs := vectorGrants(t)
	mut := func(i int, f func(*build.Grant)) build.Grant {
		g := gs[i]
		g.Recipients = slices.Clone(g.Recipients)
		f(&g)
		return g
	}
	bad := map[string]build.Grant{
		"no session":            mut(0, func(g *build.Grant) { g.Session = core.Address{} }),
		"session is owner":      mut(0, func(g *build.Grant) { g.Session = g.Owner }),
		"no recipients":         mut(0, func(g *build.Grant) { g.Recipients = nil }),
		"recipient is owner":    mut(0, func(g *build.Grant) { g.Recipients[0] = g.Owner }),
		"duplicate recipient":   mut(0, func(g *build.Grant) { g.Recipients[1] = g.Recipients[0] }),
		"no start":              mut(0, func(g *build.Grant) { g.Start = 0 }),
		"no expiry":             mut(0, func(g *build.Grant) { g.Expiry = 0 }),
		"start >= expiry":       mut(2, func(g *build.Grant) { g.Start = g.Expiry }),
		"token two recipients":  mut(1, func(g *build.Grant) { g.Recipients = []core.Address{gs[0].Recipients[0], gs[0].Recipients[1]} }),
		"no nonce":              mut(1, func(g *build.Grant) { g.Nonce = nil }),
		"no salt":               mut(3, func(g *build.Grant) { g.Salt = nil }),
		"no total":              mut(0, func(g *build.Grant) { g.Total = core.ZeroUnits() }),
		"per payment > total":   mut(0, func(g *build.Grant) { g.PerPayment = milliETH(600) }),
		"token per payment":     mut(1, func(g *build.Grant) { g.PerPayment = core.UnitsFromUint64(1) }),
		"period two recipients": mut(2, func(g *build.Grant) { g.Recipients = []core.Address{gs[0].Recipients[0], gs[0].Recipients[1]} }),
		"period and total":      mut(3, func(g *build.Grant) { g.Total = core.UnitsFromUint64(1) }),
	}
	for name, g := range bad {
		if _, err := g.Delegation(); err == nil {
			t.Errorf("%s: accepted invalid grant", name)
		}
	}
}

func TestRedeemRedeemBatchAndDisableRoundTripAndABIParity(t *testing.T) {
	gs := vectorGrants(t)
	owner := gs[0].Owner
	session := gs[0].Session
	alexK := gs[0].Recipients[0]
	alexM := gs[0].Recipients[1]
	usdc := gs[1].Token

	ethK, _ := build.ETH(core.Anvil, owner, alexK, milliETH(50))
	tokK, _ := build.ERC20(core.Anvil, owner, usdc, alexK, core.UnitsFromUint64(5_000_000))
	tokM, _ := build.ERC20(core.Anvil, owner, usdc, alexM, core.UnitsFromUint64(1_000_000))

	// Single redemption matches 1-element RedeemBatch byte-for-byte.
	d2 := signedGrant(t, gs[2])
	single, err := build.Redeem(gs[2], d2, ethK)
	if err != nil {
		t.Fatal(err)
	}
	if single.From != session || single.To != registry.FrameworkAddress(registry.DelegationManager) || !single.Value.IsZero() {
		t.Fatalf("single envelope: %+v", single)
	}
	rs := []build.Redemption{
		{Grant: gs[2], Delegation: d2, Payment: ethK},
		{Grant: gs[3], Delegation: signedGrant(t, gs[3]), Payment: tokK},
		{Grant: gs[1], Delegation: signedGrant(t, gs[1]), Payment: tokM},
	}
	batch1, err := build.RedeemBatch(rs[:1])
	if err != nil || !bytes.Equal(single.Data, batch1.Data) {
		t.Fatalf("Redeem != RedeemBatch[:1]: err=%v", err)
	}

	// Multi-redemption batch (DT-39) decodes with RedeemAll and fails single Redeem.
	batch3, err := build.RedeemBatch(rs)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := decode.Redeem(batch3.Data); err == nil {
		t.Fatal("decode.Redeem accepted batch of 3")
	}
	decodedAll, err := decode.RedeemAll(batch3.Data)
	if err != nil || len(decodedAll) != 3 {
		t.Fatalf("decode.RedeemAll: len=%d err=%v", len(decodedAll), err)
	}

	wants := []decode.Expected{
		{Native: true, Recipient: alexK, Amount: milliETH(50)},
		{Token: usdc, Recipient: alexK, Amount: core.UnitsFromUint64(5_000_000)},
		{Token: usdc, Recipient: alexM, Amount: core.UnitsFromUint64(1_000_000)},
	}
	for i, r := range rs {
		ctxBytes, err := build.PermissionContext(r.Delegation)
		if err != nil {
			t.Fatal(err)
		}
		stored, err := decode.PermissionContext(ctxBytes)
		if err != nil {
			t.Fatal(err)
		}
		if diff := decode.CompareRedemption(decodedAll[i], stored[0], wants[i]); len(diff) != 0 {
			t.Errorf("redemption %d diffs: %v", i, diff)
		}
	}

	// Disable round-trip and selector verification.
	disPl, err := build.Disable(core.Anvil, d2)
	if err != nil {
		t.Fatal(err)
	}
	wantDisSel := crypto.Keccak256([]byte("disableDelegation((address,address,bytes32,(address,bytes,bytes)[],uint256,bytes))"))[:4]
	if !bytes.Equal(disPl.Data[:4], wantDisSel) {
		t.Fatalf("disableDelegation selector = %x, want %x", disPl.Data[:4], wantDisSel)
	}
	disDecoded, err := decode.Disable(disPl.Data)
	if err != nil || disDecoded.Delegator != d2.Delegator || disDecoded.Delegate != d2.Delegate ||
		disDecoded.Salt != d2.Salt || len(disDecoded.Caveats) != len(d2.Caveats) || !bytes.Equal(disDecoded.Signature, d2.Signature) {
		t.Fatalf("decode.Disable: %+v err=%v", disDecoded, err)
	}

	// Cross-verify pure-Go ABI encoding against go-ethereum/accounts/abi (test-only!)
	// to prove 100% byte-for-byte Solidity ABI parity for PermissionContext,
	// redeemDelegations, and disableDelegation.
	type abiCaveat struct {
		Enforcer common.Address
		Terms    []byte
		Args     []byte
	}
	type abiDelegation struct {
		Delegate  common.Address
		Delegator common.Address
		Authority common.Hash
		Caveats   []abiCaveat
		Salt      *big.Int
		Signature []byte
	}
	toABI := func(d build.Delegation) abiDelegation {
		cs := make([]abiCaveat, len(d.Caveats))
		for i, c := range d.Caveats {
			cs[i] = abiCaveat{Enforcer: common.Address(c.Enforcer), Terms: c.Terms, Args: c.Args}
		}
		return abiDelegation{
			Delegate:  common.Address(d.Delegate),
			Delegator: common.Address(d.Delegator),
			Authority: common.Hash(d.Authority),
			Caveats:   cs,
			Salt:      d.Salt.BigInt(),
			Signature: d.Signature,
		}
	}
	delTupleType, err := abi.NewType("tuple[]", "", []abi.ArgumentMarshaling{
		{Name: "delegate", Type: "address"},
		{Name: "delegator", Type: "address"},
		{Name: "authority", Type: "bytes32"},
		{Name: "caveats", Type: "tuple[]", Components: []abi.ArgumentMarshaling{
			{Name: "enforcer", Type: "address"},
			{Name: "terms", Type: "bytes"},
			{Name: "args", Type: "bytes"},
		}},
		{Name: "salt", Type: "uint256"},
		{Name: "signature", Type: "bytes"},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctxArgs := abi.Arguments{{Type: delTupleType}}

	mgrABI, err := abi.JSON(strings.NewReader(`[
		{"type":"function","name":"redeemDelegations","inputs":[{"name":"permissionContexts","type":"bytes[]"},{"name":"modes","type":"bytes32[]"},{"name":"executionCallDatas","type":"bytes[]"}],"outputs":[]},
		{"type":"function","name":"disableDelegation","inputs":[{"name":"_delegation","type":"tuple","components":[{"name":"delegate","type":"address"},{"name":"delegator","type":"address"},{"name":"authority","type":"bytes32"},{"name":"caveats","type":"tuple[]","components":[{"name":"enforcer","type":"address"},{"name":"terms","type":"bytes"},{"name":"args","type":"bytes"}]},{"name":"salt","type":"uint256"},{"name":"signature","type":"bytes"}]}],"outputs":[]}
	]`))
	if err != nil {
		t.Fatal(err)
	}

	var abiCtxs [][]byte
	var abiExecs [][]byte
	for _, r := range rs {
		pureCtx, _ := build.PermissionContext(r.Delegation)
		refCtx, err := ctxArgs.Pack([]abiDelegation{toABI(r.Delegation)})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(pureCtx, refCtx) {
			t.Fatalf("PermissionContext pure-Go != accounts/abi")
		}
		abiCtxs = append(abiCtxs, refCtx)
		valWord := make([]byte, 32)
		r.Payment.Value.BigInt().FillBytes(valWord)
		abiExecs = append(abiExecs, slices.Concat(r.Payment.To[:], valWord, r.Payment.Data))
	}
	refBatch3, err := mgrABI.Pack("redeemDelegations", abiCtxs, make([][32]byte, len(rs)), abiExecs)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(batch3.Data, refBatch3) {
		t.Fatal("RedeemBatch pure-Go calldata != go-ethereum accounts/abi")
	}

	refDisable, err := mgrABI.Pack("disableDelegation", toABI(d2))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(disPl.Data, refDisable) {
		t.Fatal("Disable pure-Go calldata != go-ethereum accounts/abi")
	}

	// Refusal checks for RedeemBatch bounds and mismatched redemptions.
	otherSession := rs[1]
	otherSession.Grant.Session = alexM
	otherSession.Delegation.Delegate = alexM
	unsigned, _ := gs[0].Delegation()
	for name, badBatch := range map[string][]build.Redemption{
		"empty":         nil,
		"eleven":        slices.Repeat(rs[:1], 11),
		"other session": {rs[0], otherSession},
		"unsigned":      {{Grant: gs[0], Delegation: unsigned, Payment: ethK}},
		"wrong payee":   {{Grant: gs[1], Delegation: signedGrant(t, gs[1]), Payment: tokK}},
	} {
		if _, err := build.RedeemBatch(badBatch); err == nil {
			t.Errorf("%s: RedeemBatch accepted invalid input", name)
		}
	}
}
