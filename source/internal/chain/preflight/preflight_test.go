package preflight

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"strconv"
	"strings"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/core/types"
)

type fakeRPC struct {
	reg             registry.Registry
	codeByAddr      map[string]string
	balanceByAddr   map[string]string
	tokenBalByAddr  map[string]string
	changedDecimals bool
	nonceHex        string
	nonceBlockArgs  []any
}

func newFakeRPC(reg registry.Registry) *fakeRPC {
	return &fakeRPC{
		reg:            reg,
		codeByAddr:     map[string]string{},
		balanceByAddr:  map[string]string{},
		tokenBalByAddr: map[string]string{},
		nonceHex:       "0x3",
	}
}

func (f *fakeRPC) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	switch method {
	case "eth_chainId":
		return json.RawMessage(`"0x7a69"`), nil
	case "eth_getBlockByNumber":
		h := types.Header{Number: big.NewInt(7), Difficulty: big.NewInt(0), Time: 1_700_000_000}
		raw, _ := json.Marshal(&h)
		var obj map[string]any
		_ = json.Unmarshal(raw, &obj)
		obj["hash"] = h.Hash().Hex()
		return json.Marshal(obj)
	case "eth_getCode":
		addr := strings.ToLower(args[0].(string))
		if code, ok := f.codeByAddr[addr]; ok {
			return json.RawMessage(`"` + code + `"`), nil
		}
		for _, tok := range f.reg.Tokens() {
			if !tok.IsNative() && strings.EqualFold(tok.Address.LowerHex(), addr) {
				return json.RawMessage(`"0x6000"`), nil
			}
		}
		if strings.EqualFold(registry.FrameworkAddress(registry.DelegationManager).LowerHex(), addr) {
			return json.RawMessage(`"0x6000"`), nil
		}
		return json.RawMessage(`"0x"`), nil
	case "eth_getTransactionCount":
		f.nonceBlockArgs = append(f.nonceBlockArgs, args[1])
		return json.RawMessage(`"` + f.nonceHex + `"`), nil
	case "eth_getBalance":
		addr := strings.ToLower(args[0].(string))
		if bal, ok := f.balanceByAddr[addr]; ok {
			return json.RawMessage(`"` + bal + `"`), nil
		}
		return json.RawMessage(`"0x64"`), nil // 100 wei
	case "eth_call":
		callObj := args[0].(map[string]any)
		to := strings.ToLower(callObj["to"].(string))
		data := callObj["data"].(string)
		if strings.HasPrefix(data, "0x313ce567") {
			dec := "6"
			if addr, err := core.ParseAddress(to); err == nil {
				if tok, ok := f.reg.ByAddress(addr); ok {
					dec = strconv.FormatUint(uint64(tok.Decimals), 16)
				}
			}
			if f.changedDecimals {
				dec = "7"
			}
			return json.RawMessage(`"0x` + strings.Repeat("0", 64-len(dec)) + dec + `"`), nil
		}
		if strings.HasPrefix(data, "0x70a08231") {
			owner := "0x" + data[len(data)-40:]
			if v, ok := f.tokenBalByAddr[strings.ToLower(owner)]; ok {
				return json.RawMessage(`"0x` + strings.Repeat("0", 64-len(v)) + v + `"`), nil
			}
			return json.RawMessage(`"0x` + strings.Repeat("0", 62) + `64"`), nil // 100 units
		}
	}
	return nil, errors.New("unexpected RPC call: " + method)
}

func mustAddr(t *testing.T, s string) core.Address {
	t.Helper()
	a, err := core.ParseAddress(s)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func makePayment(reg registry.Registry, from, to core.Address, asset string, amt uint64) chain.Payment {
	tok, _ := reg.BySymbol(asset)
	return chain.Payment{
		ChainID:  reg.ChainID,
		From:     from,
		To:       to,
		Asset:    tok.Symbol,
		Token:    tok.Address,
		Amount:   core.UnitsFromUint64(amt),
		Decimals: tok.Decimals,
	}
}

func eip7702CodeHex(target core.Address) string {
	return "0xef0100" + hex.EncodeToString(target[:])
}

func TestPrepareETHAndERC20AndLatestNonce(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	rpcMock := newFakeRPC(reg)
	reader, _ := read.NewReader(rpcMock, core.Anvil, read.ProfileOptions{})

	sender := mustAddr(t, "0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc")
	recip := mustAddr(t, "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")

	for _, asset := range []string{"ETH", "USDC"} {
		res, err := Prepare(context.Background(), reader, reg, makePayment(reg, sender, recip, asset, 20))
		if err != nil {
			t.Fatalf("%s: %v", asset, err)
		}
		if res.Head.Number != 7 || res.Nonce != 3 || res.AssetBalance.String() != "100" ||
			res.SenderDelegated || res.Payload.Hash() == ([32]byte{}) {
			t.Fatalf("%s: unexpected result %+v", asset, res)
		}
	}
	for _, arg := range rpcMock.nonceBlockArgs {
		if arg != "latest" {
			t.Fatalf("Nonce used %v, want strictly \"latest\"", arg)
		}
	}
}

func TestPrepareClosesAllLineageBRecipientAndSenderBytecodeSeams(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	usdc, _ := reg.BySymbol("USDC")
	rpcMock := newFakeRPC(reg)
	reader, _ := read.NewReader(rpcMock, core.Anvil, read.ProfileOptions{})

	sender := mustAddr(t, "0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc")
	recip := mustAddr(t, "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")

	// 1. Zero recipient refused.
	if _, err := Prepare(context.Background(), reader, reg, makePayment(reg, sender, core.Address{}, "ETH", 10)); !errors.Is(err, ErrRecipient) {
		t.Fatalf("zero recipient err = %v, want ErrRecipient", err)
	}
	// 2. Self-transfer refused.
	if _, err := Prepare(context.Background(), reader, reg, makePayment(reg, sender, sender, "ETH", 10)); !errors.Is(err, ErrRecipient) {
		t.Fatalf("self-transfer err = %v, want ErrRecipient", err)
	}
	// 3. Listed token contract as recipient refused.
	if _, err := Prepare(context.Background(), reader, reg, makePayment(reg, sender, usdc.Address, "USDC", 10)); !errors.Is(err, ErrRecipient) {
		t.Fatalf("token-contract recipient err = %v, want ErrRecipient", err)
	}
	// 4. Framework contract as recipient refused.
	dm := registry.FrameworkAddress(registry.DelegationManager)
	if _, err := Prepare(context.Background(), reader, reg, makePayment(reg, sender, dm, "ETH", 10)); !errors.Is(err, ErrRecipient) {
		t.Fatalf("framework-contract recipient err = %v, want ErrRecipient", err)
	}
	// 5. Reserved / precompile / EIP-7708 system recipient refused.
	for _, raw := range []string{
		"0x0000000000000000000000000000000000000001",
		"0x00000000000000000000000000000000000000ff",
		"0xfffffffffffffffffffffffffffffffffffffffe",
		"0x000F3df6D732807Ef1319fB7B8bB8522d0Beac02",
	} {
		if _, err := Prepare(context.Background(), reader, reg, makePayment(reg, sender, mustAddr(t, raw), "ETH", 10)); !errors.Is(err, ErrRecipient) {
			t.Fatalf("reserved recipient %s err = %v, want ErrRecipient", raw, err)
		}
	}

	// 6. EIP-7702 23-byte 0xef0100... sender -> accepted with SenderDelegated = true and target decoded!
	delegator := registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)
	rpcMock.codeByAddr[sender.LowerHex()] = eip7702CodeHex(delegator)
	res, err := Prepare(context.Background(), reader, reg, makePayment(reg, sender, recip, "ETH", 10))
	if err != nil {
		t.Fatalf("EIP-7702 sender rejected: %v", err)
	}
	if !res.SenderDelegated || res.SenderDelegateTarget != delegator {
		t.Fatalf("EIP-7702 sender: delegated=%v target=%s, want true/%s", res.SenderDelegated, res.SenderDelegateTarget, delegator)
	}

	// 7. Arbitrary non-7702 contract sender bytecode (including wrong length or wrong magic) -> ErrSenderCode!
	for name, badCode := range map[string]string{
		"arbitrary contract":   "0x6080604052",
		"wrong magic 0xef0101": "0xef0101" + hex.EncodeToString(delegator[:]),
		"short 22 bytes":       "0xef0100" + hex.EncodeToString(delegator[:19]),
		"long 24 bytes":        "0xef0100" + hex.EncodeToString(delegator[:]) + "00",
	} {
		rpcMock.codeByAddr[sender.LowerHex()] = badCode
		if _, err := Prepare(context.Background(), reader, reg, makePayment(reg, sender, recip, "ETH", 10)); !errors.Is(err, ErrSenderCode) {
			t.Errorf("%s: err = %v, want ErrSenderCode", name, err)
		}
	}

	// 8. Insufficient balance and changed token decimals refused.
	delete(rpcMock.codeByAddr, sender.LowerHex())
	rpcMock.balanceByAddr[sender.LowerHex()] = "0x5"
	_, err = Prepare(context.Background(), reader, reg, makePayment(reg, sender, recip, "ETH", 10))
	var short *ShortfallError
	if !errors.Is(err, ErrInsufficient) || !errors.As(err, &short) || short.Asset != "ETH" || short.Decimals != 18 || short.Missing.Int64() != 5 {
		t.Fatalf("insufficient ETH err = %v (%+v), want a shortfall of 5 wei", err, short)
	}
	rpcMock.balanceByAddr[sender.LowerHex()] = "0x64"
	rpcMock.changedDecimals = true
	if _, err := Prepare(context.Background(), reader, reg, makePayment(reg, sender, recip, "USDC", 10)); !errors.Is(err, read.ErrToken) {
		t.Fatalf("changed decimals err = %v, want read.ErrToken", err)
	}
}

func TestCheckBatchAggregatesBalancesAndValidatesEIP7702Sender(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	rpcMock := newFakeRPC(reg)
	reader, _ := read.NewReader(rpcMock, core.Anvil, read.ProfileOptions{})

	sender := mustAddr(t, "0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc")
	r1 := mustAddr(t, "0x1111111111111111111111111111111111111111")
	r2 := mustAddr(t, "0x2222222222222222222222222222222222222222")
	delegator := registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)
	rpcMock.codeByAddr[sender.LowerHex()] = eip7702CodeHex(delegator)

	// 2 legs: 60 ETH + 30 USDC (balances are 100 ETH, 100 USDC) -> succeeds.
	payments := []chain.Payment{
		makePayment(reg, sender, r1, "ETH", 60),
		makePayment(reg, sender, r2, "USDC", 30),
	}
	res, err := CheckBatch(context.Background(), reader, reg, sender, payments)
	if err != nil {
		t.Fatalf("CheckBatch: %v", err)
	}
	if !res.SenderDelegated || res.SenderDelegateTarget != delegator || len(res.LegPayloads) != 2 || res.Payload.To != sender {
		t.Fatalf("unexpected CheckBatch result: %+v", res)
	}

	// Aggregate ETH across 2 legs (60 + 50 = 110 > 100 balance) -> ErrInsufficient even though each leg < 100!
	overSum := []chain.Payment{
		makePayment(reg, sender, r1, "ETH", 60),
		makePayment(reg, sender, r2, "ETH", 50),
	}
	_, err = CheckBatch(context.Background(), reader, reg, sender, overSum)
	var short *ShortfallError
	if !errors.Is(err, ErrInsufficient) || !errors.As(err, &short) || short.Asset != "ETH" || short.Missing.Int64() != 10 {
		t.Fatalf("over-sum batch err = %v (%+v), want a shortfall of 10 wei", err, short)
	}

	// Single-leg batch (<2) refused.
	if _, err := CheckBatch(context.Background(), reader, reg, sender, payments[:1]); !errors.Is(err, ErrBatch) {
		t.Fatalf("1-leg batch err = %v, want ErrBatch", err)
	}
	// Unsafe recipient inside batch refused.
	badLeg := []chain.Payment{
		makePayment(reg, sender, r1, "ETH", 10),
		makePayment(reg, sender, sender, "USDC", 10),
	}
	if _, err := CheckBatch(context.Background(), reader, reg, sender, badLeg); !errors.Is(err, ErrRecipient) {
		t.Fatalf("self-recipient in batch err = %v, want ErrRecipient", err)
	}
	// Arbitrary contract sender refused.
	rpcMock.codeByAddr[sender.LowerHex()] = "0x6000"
	if _, err := CheckBatch(context.Background(), reader, reg, sender, payments); !errors.Is(err, ErrSenderCode) {
		t.Fatalf("contract sender batch err = %v, want ErrSenderCode", err)
	}
}

func TestCheckRedemptionSingleAndMultiGrant(t *testing.T) {
	reg, _ := registry.Load(core.Anvil)
	usdc, _ := reg.BySymbol("USDC")
	rpcMock := newFakeRPC(reg)
	reader, _ := read.NewReader(rpcMock, core.Anvil, read.ProfileOptions{})

	owner := mustAddr(t, "0x9965507D1a55bcC2695C58ba16FB37d819B0A4dc")
	session := mustAddr(t, "0x14dC79964da2C08b23698B3D3cc7Ca32193d9955")
	r1 := mustAddr(t, "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")
	r2 := mustAddr(t, "0xa0Ee7A142d267C1f36714E4a8F75612F20a79720")

	delegatorImpl := registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)
	rpcMock.codeByAddr[owner.LowerHex()] = eip7702CodeHex(delegatorImpl)

	n0 := core.UnitsFromUint64(0)
	salt := core.UnitsFromUint64(7)
	gETH := build.Grant{
		Owner:      owner,
		Session:    session,
		Recipients: []core.Address{r1, r2},
		Total:      core.UnitsFromUint64(80),
		Start:      1_900_000_000,
		Expiry:     2_000_000_000,
		Nonce:      &n0,
		Salt:       &salt,
	}
	dETH, err := gETH.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	dETH.Signature = bytes.Repeat([]byte{0x11}, 65)

	gUSDC := build.Grant{
		Owner:      owner,
		Session:    session,
		Token:      usdc.Address,
		Recipients: []core.Address{r2},
		Total:      core.UnitsFromUint64(80),
		Start:      1_900_000_000,
		Expiry:     2_000_000_000,
		Nonce:      &n0,
		Salt:       &salt,
	}
	dUSDC, err := gUSDC.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	dUSDC.Signature = bytes.Repeat([]byte{0x22}, 65)

	inputs := []RedemptionInput{
		{Grant: gETH, Delegation: dETH, Payment: makePayment(reg, owner, r1, "ETH", 40)},
		{Grant: gUSDC, Delegation: dUSDC, Payment: makePayment(reg, owner, r2, "USDC", 50)},
	}
	res, err := CheckRedemption(context.Background(), reader, reg, inputs)
	if err != nil {
		t.Fatalf("CheckRedemption: %v", err)
	}
	if !res.AllOwnersDelegated || !res.OwnerDelegated[owner] || res.SessionNonce != 3 ||
		res.Payload.From != session || res.Payload.To != registry.FrameworkAddress(registry.DelegationManager) {
		t.Fatalf("unexpected CheckRedemption result: %+v", res)
	}

	// Owner delegated to an unexpected contract -> ErrDelegation!
	rpcMock.codeByAddr[owner.LowerHex()] = eip7702CodeHex(r1)
	if _, err := CheckRedemption(context.Background(), reader, reg, inputs[:1]); !errors.Is(err, ErrDelegation) {
		t.Fatalf("wrong owner delegator err = %v, want ErrDelegation", err)
	}

	// Owner has arbitrary non-7702 contract bytecode -> ErrSenderCode!
	rpcMock.codeByAddr[owner.LowerHex()] = "0x6000"
	if _, err := CheckRedemption(context.Background(), reader, reg, inputs[:1]); !errors.Is(err, ErrSenderCode) {
		t.Fatalf("contract owner err = %v, want ErrSenderCode", err)
	}

	// Missing DelegationManager code on-chain -> ErrDelegation!
	rpcMock.codeByAddr[owner.LowerHex()] = eip7702CodeHex(delegatorImpl)
	rpcMock.codeByAddr[registry.FrameworkAddress(registry.DelegationManager).LowerHex()] = "0x"
	if _, err := CheckRedemption(context.Background(), reader, reg, inputs[:1]); !errors.Is(err, ErrDelegation) {
		t.Fatalf("missing DelegationManager err = %v, want ErrDelegation", err)
	}

	// Unsigned delegation refused.
	delete(rpcMock.codeByAddr, registry.FrameworkAddress(registry.DelegationManager).LowerHex())
	unsigned := inputs[0]
	unsigned.Delegation.Signature = nil
	if _, err := CheckRedemption(context.Background(), reader, reg, []RedemptionInput{unsigned}); !errors.Is(err, ErrDelegation) {
		t.Fatalf("unsigned delegation err = %v, want ErrDelegation", err)
	}

	// Aggregate owner spend across 2 ETH redemptions exceeding owner balance -> ErrInsufficient!
	overETH := []RedemptionInput{
		{Grant: gETH, Delegation: dETH, Payment: makePayment(reg, owner, r1, "ETH", 60)},
		{Grant: gETH, Delegation: dETH, Payment: makePayment(reg, owner, r2, "ETH", 50)},
	}
	if _, err := CheckRedemption(context.Background(), reader, reg, overETH); !errors.Is(err, ErrInsufficient) {
		t.Fatalf("aggregate insufficient owner balance err = %v, want ErrInsufficient", err)
	}
}
