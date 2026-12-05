package decode

import (
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

func sepoliaRegistries(t *testing.T) (registry.Protocols, registry.Registry) {
	t.Helper()
	p, err := registry.LoadProtocols(core.Sepolia)
	if err != nil || p.Flash == nil {
		t.Fatalf("Sepolia protocols: %+v, %v", p.Flash, err)
	}
	tokens, err := registry.Load(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	return p, tokens
}

func flashRunData(token core.Address, source, loan, buy, sell uint64) []byte {
	w := func(n *big.Int) []byte { return n.FillBytes(make([]byte, 32)) }
	u := func(v uint64) []byte { return w(new(big.Int).SetUint64(v)) }
	data := append([]byte{}, selFlashRun...)
	for _, word := range [][]byte{u(source), u(loan), addressWordDecode(token), u(2_000_000), u(buy), u(sell), u(1), u(5), u(1_900_000_000)} {
		data = append(data, word...)
	}
	return data
}

// The deployer call and the run on the sender's own receiver decode through DecodeCall,
// pay only the sender, and touch only registry contracts (DA-107).
func TestFlashCallsDecodeAsTypedCalls(t *testing.T) {
	p, tokens := sepoliaRegistries(t)
	owner, stranger := mustDecodeAddress(defiOwner), mustDecodeAddress(defiStranger)
	usdc, _ := tokens.BySymbol("USDC")
	link, _ := tokens.BySymbol("LINK")
	if keccakSelector("run((uint8,uint24,address,uint256,uint24,uint24,uint256,uint256,uint256))") != [4]byte(selFlashRun) {
		t.Fatal("run selector does not match its signature")
	}
	deploy := append(append(addressWordDecode(owner), FlashCreationCode()...), addressWordDecode(owner)...)
	receiver := FlashReceiver(p.Flash.Create2Deployer, owner)
	payload := func(from, to core.Address, data []byte) chain.Payload {
		return chain.Payload{ChainID: core.Sepolia, From: from, To: to, Data: data}
	}

	c, err := VerifyCall(payload(owner, p.Flash.Create2Deployer, deploy), owner, p, tokens)
	if err != nil || c.Kind != KindFlashDeploy || c.Recipient != owner {
		t.Fatalf("deploy: %+v, %v", c, err)
	}
	if _, err := VerifyCall(payload(stranger, p.Flash.Create2Deployer, deploy), stranger, p, tokens); !errors.Is(err, ErrForeignProceeds) {
		t.Fatalf("deploy for another owner: %v", err)
	}
	bad := append([]byte{}, deploy...)
	bad[40] ^= 1
	if _, err := VerifyCall(payload(owner, p.Flash.Create2Deployer, bad), owner, p, tokens); !errors.Is(err, ErrMalformed) {
		t.Fatalf("deploy of other code: %v", err)
	}

	c, err = VerifyCall(payload(owner, receiver, flashRunData(usdc.Address, 1, 3000, 500, 100)), owner, p, tokens)
	if err != nil || c.Kind != KindFlashArbitrage || c.Recipient != owner || c.Token != usdc.Address || c.Amount.String() != "2000000" ||
		c.Flash.Source != 1 || c.Flash.LoanFee != 3000 || c.Flash.MinProfit.String() != "5" || c.Deadline != 1_900_000_000 {
		t.Fatalf("run: %+v, %v", c, err)
	}
	// Another sender's receiver is not a target this sender can call.
	if _, err := VerifyCall(payload(stranger, receiver, flashRunData(usdc.Address, 1, 3000, 500, 100)), stranger, p, tokens); !errors.Is(err, ErrUnknownCall) {
		t.Fatalf("run on another owner's receiver: %v", err)
	}
	if _, err := VerifyCall(payload(owner, receiver, flashRunData(link.Address, 1, 3000, 500, 100)), owner, p, tokens); !errors.Is(err, ErrForeignTarget) {
		t.Fatalf("run borrowing LINK: %v", err)
	}
	// Only a Uniswap V3 pool lends: the receiver's Balancer path (source 0) is never signed.
	if _, err := VerifyCall(payload(owner, receiver, flashRunData(usdc.Address, 0, 0, 500, 100)), owner, p, tokens); !errors.Is(err, ErrMalformed) {
		t.Fatalf("run borrowing from Balancer: %v", err)
	}
	// CheckTargets ties the target to the recipient's receiver, whatever the decoder saw.
	c.Recipient = stranger
	if err := CheckTargets(c, p, tokens); !errors.Is(err, ErrForeignTarget) {
		t.Fatalf("run whose recipient does not own the target: %v", err)
	}
	if err := CheckOwnProceeds(c, owner); !errors.Is(err, ErrForeignProceeds) {
		t.Fatalf("run paying another account: %v", err)
	}
}
