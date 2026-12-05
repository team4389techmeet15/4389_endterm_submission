package cctp

import (
	"bytes"
	"errors"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/core"
)

const burnSignature = "depositForBurnWithHook(uint256,uint32,bytes32,address,bytes32,uint256,uint32,bytes)"

var owner = core.Address{0x11, 0x22, 0x33, 0x44, 0x55, 0x66, 0x77, 0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff, 0x01, 0x02, 0x03, 0x04, 0x05}

func validBurn() Burn {
	return Burn{Amount: big.NewInt(5_000_000), DestinationDomain: BaseDomain, Owner: owner, MaxFee: big.NewInt(500), Finality: FastFinality}
}

func TestSelectorsMatchTheirSignatures(t *testing.T) {
	if got := crypto.Keccak256([]byte(burnSignature))[:4]; !bytes.Equal(got, Selector[:]) {
		t.Fatalf("Selector = %x, want %x", Selector, got)
	}
	call, err := BuildApprove(core.Sepolia, big.NewInt(1))
	if err != nil {
		t.Fatal(err)
	}
	if got := crypto.Keccak256([]byte("approve(address,uint256)"))[:4]; !bytes.Equal(call.Data[:4], got) {
		t.Fatalf("approve selector = %x, want %x", call.Data[:4], got)
	}
	if string(bytes.TrimRight(Hook[:], "\x00")) != "cctp-forward" {
		t.Fatalf("Hook = %q", Hook)
	}
}

// BuildBurn encodes exactly what go-ethereum's ABI encoder produces for the same arguments.
func TestBuildBurnMatchesTheABIEncoding(t *testing.T) {
	b := validBurn()
	call, err := BuildBurn(core.Sepolia, b)
	if err != nil {
		t.Fatal(err)
	}
	if call.To != Messenger || call.Value.Sign() != 0 {
		t.Fatalf("call to %x value %v, want the TokenMessenger with no value", call.To, call.Value)
	}
	typ := func(s string) abi.Type {
		ty, err := abi.NewType(s, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		return ty
	}
	args := abi.Arguments{
		{Type: typ("uint256")}, {Type: typ("uint32")}, {Type: typ("bytes32")}, {Type: typ("address")},
		{Type: typ("bytes32")}, {Type: typ("uint256")}, {Type: typ("uint32")}, {Type: typ("bytes")},
	}
	var recipient [32]byte
	copy(recipient[12:], owner[:])
	want, err := args.Pack(b.Amount, b.DestinationDomain, recipient, common.Address(USDC), [32]byte{}, b.MaxFee, b.Finality, Hook[:])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(call.Data[:4], Selector[:]) || !bytes.Equal(call.Data[4:], want) {
		t.Fatalf("burn data\n got %x\nwant %x%x", call.Data, Selector, want)
	}
}

func TestBuildApproveEncodesSpenderAndAmount(t *testing.T) {
	amount := new(big.Int).SetUint64(123_456_789)
	call, err := BuildApprove(core.Sepolia, amount)
	if err != nil {
		t.Fatal(err)
	}
	if call.To != USDC || len(call.Data) != 4+64 {
		t.Fatalf("approve call = %+v", call)
	}
	if !bytes.Equal(call.Data[4+12:4+32], Messenger[:]) || new(big.Int).SetBytes(call.Data[36:]).Cmp(amount) != 0 {
		t.Fatalf("approve args = %x", call.Data[4:])
	}
	for _, bad := range []*big.Int{nil, big.NewInt(0), big.NewInt(-1)} {
		if _, err := BuildApprove(core.Sepolia, bad); !errors.Is(err, ErrBurn) {
			t.Errorf("approve %v = %v", bad, err)
		}
	}
	if _, err := BuildApprove(core.Anvil, amount); !errors.Is(err, ErrBurn) {
		t.Error("approve built for a chain other than Sepolia")
	}
}

func TestBurnValidate(t *testing.T) {
	if err := validBurn().Validate(); err != nil {
		t.Fatalf("valid burn: %v", err)
	}
	for name, edit := range map[string]func(*Burn){
		"nil amount":         func(b *Burn) { b.Amount = nil },
		"zero amount":        func(b *Burn) { b.Amount = big.NewInt(0) },
		"negative amount":    func(b *Burn) { b.Amount = big.NewInt(-1) },
		"zero owner":         func(b *Burn) { b.Owner = core.Address{} },
		"nil max fee":        func(b *Burn) { b.MaxFee = nil },
		"negative max fee":   func(b *Burn) { b.MaxFee = big.NewInt(-1) },
		"fee equals amount":  func(b *Burn) { b.MaxFee = new(big.Int).Set(b.Amount) },
		"unknown domain":     func(b *Burn) { b.DestinationDomain = 99 },
		"unknown finality":   func(b *Burn) { b.Finality = 1500 },
		"ethereum as target": func(b *Burn) { b.DestinationDomain = 0 },
	} {
		b := validBurn()
		edit(&b)
		if err := b.Validate(); !errors.Is(err, ErrBurn) {
			t.Errorf("%s: Validate = %v, want ErrBurn", name, err)
		}
		if _, err := BuildBurn(core.Sepolia, b); !errors.Is(err, ErrBurn) {
			t.Errorf("%s: BuildBurn = %v, want ErrBurn", name, err)
		}
	}
	for _, edge := range []Burn{
		{Amount: big.NewInt(1), DestinationDomain: OPDomain, Owner: owner, MaxFee: big.NewInt(0), Finality: StandardFinality},
		{Amount: big.NewInt(500_000), DestinationDomain: BaseDomain, Owner: owner, MaxFee: big.NewInt(100), Finality: FastFinality},
		{Amount: big.NewInt(1_000_000), DestinationDomain: OPDomain, Owner: owner, MaxFee: big.NewInt(0), Finality: StandardFinality},
		{Amount: big.NewInt(500_000_000), DestinationDomain: ArbitrumDomain, Owner: owner, MaxFee: big.NewInt(99_999_999), Finality: FastFinality},
	} {
		if err := edge.Validate(); err != nil {
			t.Errorf("edge burn %+v: %v", edge, err)
		}
	}
	if _, err := BuildBurn(core.Anvil, validBurn()); !errors.Is(err, ErrBurn) {
		t.Error("burn built for a chain other than Sepolia")
	}
}

func TestPinsComeFromTheSepoliaList(t *testing.T) {
	if Messenger.IsZero() || USDC.IsZero() || Messenger == USDC {
		t.Fatalf("pins Messenger %x USDC %x", Messenger, USDC)
	}
}
