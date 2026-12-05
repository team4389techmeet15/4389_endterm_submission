package decode

import (
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// The deposit kinds of Proposals DA-109 and DA-110, decoded with the embedded Sepolia lists.

func sepoliaLists(t *testing.T) (registry.Protocols, registry.Registry) {
	t.Helper()
	p, err := registry.LoadProtocols(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	return p, tokens
}

func words(sel [4]byte, ws ...[]byte) []byte {
	out := append([]byte{}, sel[:]...)
	for _, w := range ws {
		out = append(out, w...)
	}
	return out
}

func addrW(a core.Address) []byte { w := make([]byte, wordSize); copy(w[12:], a[:]); return w }
func bigW(n *big.Int) []byte      { return n.FillBytes(make([]byte, wordSize)) }

func opDeposit(to core.Address) []byte {
	return words([4]byte{0x9a, 0x2a, 0xc6, 0xd5}, addrW(to), uintWord(200000), uintWord(96), uintWord(0))
}

func retryable(to core.Address, amount, submission, gasPrice *big.Int) []byte {
	return words([4]byte{0x6e, 0x6e, 0x8a, 0x6a}, addrW(to), bigW(amount), bigW(submission), addrW(to), addrW(to),
		uintWord(100000), bigW(gasPrice), uintWord(256), uintWord(0))
}

func cctpBurn(to, token core.Address, amount, maxFee uint64, domain uint64) []byte {
	return words([4]byte{0x77, 0x9b, 0x43, 0x2d}, uintWord(amount), uintWord(domain), addrW(to), addrW(token), uintWord(0),
		uintWord(maxFee), uintWord(1000), uintWord(256), uintWord(32), cctpHook[:])
}

func TestDecodeBridgeAndCCTPKinds(t *testing.T) {
	p, tokens := sepoliaLists(t)
	owner, thief := defiAddr(defiOwner), defiAddr(defiStranger)
	wei := func(n int64) core.Wei { return core.WeiFromUint64(uint64(n)) }
	amount := big.NewInt(5e15)
	submission, gasPrice := big.NewInt(1e12), big.NewInt(1e8)
	arbValue := new(big.Int).Add(amount, submission)
	arbValue.Add(arbValue, new(big.Int).Mul(big.NewInt(100000), gasPrice))
	arbWei, _ := core.WeiFromBigInt(arbValue)
	usdc := p.CCTP.USDC

	ok := []struct {
		name string
		p    chain.Payload
		want DefiCall
	}{
		{"base deposit", chain.Payload{To: p.Bridges.BaseSepolia.StandardBridge, Value: wei(5e15), Data: opDeposit(owner)},
			DefiCall{Kind: KindOPDepositETH, Target: p.Bridges.BaseSepolia.StandardBridge, ValueWei: wei(5e15), Amount: wei(5e15), Recipient: owner}},
		{"op deposit", chain.Payload{To: p.Bridges.OPSepolia.StandardBridge, Value: wei(7), Data: opDeposit(owner)},
			DefiCall{Kind: KindOPDepositETH, Target: p.Bridges.OPSepolia.StandardBridge, ValueWei: wei(7), Amount: wei(7), Recipient: owner}},
		{"arbitrum retryable", chain.Payload{To: p.Bridges.ArbitrumSepolia.Inbox, Value: arbWei, Data: retryable(owner, amount, submission, gasPrice)},
			DefiCall{Kind: KindArbitrumRetryable, Target: p.Bridges.ArbitrumSepolia.Inbox, ValueWei: arbWei, Amount: wei(5e15), Recipient: owner}},
		{"cctp burn", chain.Payload{To: p.CCTP.TokenMessenger, Data: cctpBurn(owner, usdc, 2_000_000, 1000, 6)},
			DefiCall{Kind: KindCCTPBurnWithHook, Target: p.CCTP.TokenMessenger, Token: usdc, Amount: wei(2_000_000), Recipient: owner,
				CCTP: CCTPCall{Domain: 6, MaxFee: wei(1000), Finality: 1000}}},
	}
	for _, tc := range ok {
		tc.p.ChainID, tc.p.From = core.Sepolia, owner
		got, err := VerifyCall(tc.p, owner, p, tokens)
		if err != nil || got != tc.want {
			t.Errorf("%s: got %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
		// The same calldata paying another account is refused.
		if err := CheckOwnProceeds(got, thief); !errors.Is(err, ErrForeignProceeds) {
			t.Errorf("%s: a thief as owner err = %v", tc.name, err)
		}
	}

	refused := []struct {
		name string
		p    chain.Payload
		want error
	}{
		{"deposit to another account", chain.Payload{To: p.Bridges.BaseSepolia.StandardBridge, Value: wei(1), Data: opDeposit(thief)}, ErrForeignProceeds},
		{"deposit without value", chain.Payload{To: p.Bridges.BaseSepolia.StandardBridge, Data: opDeposit(owner)}, ErrMalformed},
		{"deposit with a message", chain.Payload{To: p.Bridges.BaseSepolia.StandardBridge, Value: wei(1),
			Data: words([4]byte{0x9a, 0x2a, 0xc6, 0xd5}, addrW(owner), uintWord(200000), uintWord(96), uintWord(1))}, ErrMalformed},
		{"deposit with other gas", chain.Payload{To: p.Bridges.BaseSepolia.StandardBridge, Value: wei(1),
			Data: words([4]byte{0x9a, 0x2a, 0xc6, 0xd5}, addrW(owner), uintWord(1), uintWord(96), uintWord(0))}, ErrMalformed},
		{"deposit sent to the inbox", chain.Payload{To: p.Bridges.ArbitrumSepolia.Inbox, Value: wei(1), Data: opDeposit(owner)}, ErrUnknownCall},
		{"deposit sent to a portal", chain.Payload{To: p.Bridges.BaseSepolia.Portal, Value: wei(1), Data: opDeposit(owner)}, ErrUnknownCall},
		{"retryable to another account", chain.Payload{To: p.Bridges.ArbitrumSepolia.Inbox, Value: arbWei, Data: retryable(thief, amount, submission, gasPrice)}, ErrForeignProceeds},
		{"retryable value short", chain.Payload{To: p.Bridges.ArbitrumSepolia.Inbox, Value: wei(5e15), Data: retryable(owner, amount, submission, gasPrice)}, ErrMalformed},
		{"burn to another account", chain.Payload{To: p.CCTP.TokenMessenger, Data: cctpBurn(thief, usdc, 2_000_000, 1000, 6)}, ErrForeignProceeds},
		{"burn of another token", chain.Payload{To: p.CCTP.TokenMessenger, Data: cctpBurn(owner, p.WETH, 2_000_000, 1000, 6)}, ErrMalformed},
		{"burn to an unknown domain", chain.Payload{To: p.CCTP.TokenMessenger, Data: cctpBurn(owner, usdc, 2_000_000, 1000, 0)}, ErrMalformed},
		{"burn with value", chain.Payload{To: p.CCTP.TokenMessenger, Value: wei(1), Data: cctpBurn(owner, usdc, 2_000_000, 1000, 6)}, ErrMalformed},
	}
	for _, tc := range refused {
		tc.p.ChainID, tc.p.From = core.Sepolia, owner
		if _, err := VerifyCall(tc.p, owner, p, tokens); !errors.Is(err, tc.want) {
			t.Errorf("%s: err = %v, want %v", tc.name, err, tc.want)
		}
	}

	// CheckTargets ties each kind to its own registry contract.
	for name, c := range map[string]DefiCall{
		"deposit at the inbox":   {Kind: KindOPDepositETH, Target: p.Bridges.ArbitrumSepolia.Inbox},
		"retryable at a bridge":  {Kind: KindArbitrumRetryable, Target: p.Bridges.OPSepolia.StandardBridge},
		"burn of WETH":           {Kind: KindCCTPBurnWithHook, Target: p.CCTP.TokenMessenger, Token: p.WETH},
		"burn at another target": {Kind: KindCCTPBurnWithHook, Target: p.Bridges.BaseSepolia.StandardBridge, Token: usdc},
	} {
		if err := CheckTargets(c, p, tokens); !errors.Is(err, ErrForeignTarget) {
			t.Errorf("%s: err = %v, want ErrForeignTarget", name, err)
		}
	}
}

// A CCTP burn completes an exact approval pair: approve exactly the amount to the
// TokenMessenger, then burn it.
func TestCCTPBurnIsTheSpendOfItsApproval(t *testing.T) {
	p, tokens := sepoliaLists(t)
	owner := defiAddr(defiOwner)
	approve := func(n uint64) chain.Payload {
		return chain.Payload{ChainID: core.Sepolia, From: owner, To: p.CCTP.USDC,
			Data: words(registry.SelectorApprove, addrW(p.CCTP.TokenMessenger), uintWord(n))}
	}
	burn := chain.Payload{ChainID: core.Sepolia, From: owner, To: p.CCTP.TokenMessenger, Data: cctpBurn(owner, p.CCTP.USDC, 2_000_000, 1000, 3)}
	decoded := func(ps ...chain.Payload) []DefiCall {
		var out []DefiCall
		for _, x := range ps {
			c, err := VerifyCall(x, owner, p, tokens)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, c)
		}
		return out
	}
	if err := CheckApprovalPairs(decoded(approve(2_000_000), burn), owner); err != nil {
		t.Fatalf("exact pair: %v", err)
	}
	if err := CheckApprovalPairs(decoded(approve(2_000_001), burn), owner); !errors.Is(err, ErrApprovalPair) {
		t.Fatalf("approval above the burn: err = %v", err)
	}
}
