package flash

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"os/exec"
	"testing"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

func TestBuildRunAndIndependentDecodeAgree(t *testing.T) {
	d, _ := Sepolia(core.Sepolia)
	owner := must("0x1111111111111111111111111111111111111111")
	receiver, err := Create2Address(owner, CreationCode())
	if err != nil {
		t.Fatal(err)
	}
	// Only a Uniswap pool lends: a Balancer plan is refused.
	if _, err := BuildRun(core.Sepolia, receiver, Plan{Balancer, 0, d.USDC, big.NewInt(2_000_000_000), 500, 100, big.NewInt(1), big.NewInt(1), 200}, 100); err == nil {
		t.Fatal("a Balancer flash loan was built")
	}
	p := Plan{Uniswap, 3000, d.USDC, big.NewInt(2_000_000_000), 500, 100, big.NewInt(1), big.NewInt(1), 200}
	c, err := BuildRun(core.Sepolia, receiver, p, 100)
	if err != nil {
		t.Fatal(err)
	}
	got, err := decode.FlashRun(c.Data, d.USDC, d.WETH9)
	if err != nil {
		t.Fatal(err)
	}
	if got.Amount.Cmp(p.Amount) != 0 || got.BuyFee != p.BuyFee || got.SellFee != p.SellFee {
		t.Fatalf("decoded %#v", got)
	}
}

// TestDecodeKeepsTheSameCreationCode keeps the independent decoder's copy of the FlashArb
// creation code equal to this package's, so both derive the same receiver address.
func TestDecodeKeepsTheSameCreationCode(t *testing.T) {
	if !bytes.Equal(decode.FlashCreationCode(), CreationCode()) {
		t.Fatal("internal/chain/decode/flash_initcode.hex differs from internal/flash/initcode.hex")
	}
}

func TestPinnedForgeArtifactReproducible(t *testing.T) {
	forge, err := exec.LookPath("forge")
	if err != nil {
		t.Skip("forge not installed")
	}
	cmd := exec.Command(forge, "build")
	cmd.Dir = "../../contracts"
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("forge build: %v\n%s", err, out)
	}
	raw, err := os.ReadFile("../../contracts/out/FlashArb.sol/FlashArb.json")
	if err != nil {
		t.Fatal(err)
	}
	var artifact struct {
		Bytecode struct {
			Object string `json:"object"`
		} `json:"bytecode"`
		Deployed struct {
			Object string `json:"object"`
		} `json:"deployedBytecode"`
	}
	if json.Unmarshal(raw, &artifact) != nil {
		t.Fatal("malformed artifact")
	}
	if !bytes.Equal(decodeArtifact(artifact.Bytecode.Object), CreationCode()) || !bytes.Equal(decodeArtifact(artifact.Deployed.Object), decodeArtifact(runtimeHex)) {
		t.Fatal("pinned FlashArb artifact differs from forge build")
	}
}

func TestBuildRunRefusals(t *testing.T) {
	d, _ := Sepolia(core.Sepolia)
	receiver := must("0x2222222222222222222222222222222222222222")
	base := Plan{Uniswap, 3000, d.USDC, big.NewInt(1), 500, 100, big.NewInt(1), big.NewInt(1), 200}
	for name, mutate := range map[string]func(*Plan){"same loan pool": func(p *Plan) { p.LoanFee = p.BuyFee }, "past": func(p *Plan) { p.Deadline = 99 }, "zero": func(p *Plan) { p.Amount = new(big.Int) }, "token": func(p *Plan) { p.BorrowToken = core.Address{1} }} {
		t.Run(name, func(t *testing.T) {
			p := base
			mutate(&p)
			if _, err := BuildRun(core.Sepolia, receiver, p, 100); err == nil {
				t.Fatal("accepted")
			}
		})
	}
}

func TestArtifactsAndOwnerSpecificRuntime(t *testing.T) {
	a, b := must("0x1111111111111111111111111111111111111111"), must("0x2222222222222222222222222222222222222222")
	if len(CreationCode()) == 0 || bytes.Equal(ExpectedRuntime(a), ExpectedRuntime(b)) || RuntimeHash(a) == RuntimeHash(b) {
		t.Fatal("artifact did not bind owner")
	}
}

func must(s string) core.Address {
	a, err := core.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return a
}

// ExpectedRuntime must equal the code the pinned creation code really deploys, so the app
// can verify a user's receiver. The hash is of the code that Anvil 1.10.0 deployed for this
// owner through the CREATE2 deployer on a Sepolia fork (2026-11-30).
func TestExpectedRuntimeMatchesTheDeployedCode(t *testing.T) {
	owner, err := core.ParseAddress("0x00000000000000000000000000000000aE5A1E01")
	if err != nil {
		t.Fatal(err)
	}
	const deployed = "84c644f5c078d03ad7afce91fa2e03f66eb07d7b76270687721d4853e880ace1"
	if got := RuntimeHash(owner); hex.EncodeToString(got[:]) != deployed {
		t.Fatalf("ExpectedRuntime hash %x, want the deployed code's %s", got, deployed)
	}
}
