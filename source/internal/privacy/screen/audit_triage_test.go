package screen_test

import (
	"strings"
	"testing"

	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/vault"
)

func TestVHA001AndVHA008ScreenGuards(t *testing.T) {
	v, err := vault.New("conv-vha001")
	if err != nil {
		t.Fatal(err)
	}
	key63 := "0x" + strings.Repeat("1a2b3c4d", 7) + "1a2b3c4"
	key64 := "0x" + strings.Repeat("1a2b3c4d", 8)

	// Even if KnownLocalTx would return true for everything, 63-hex and suffixed /tx/0x<64-hex>z must block.
	allowAll := func(string) (bool, error) { return true, nil }
	for _, tc := range []struct {
		name string
		text string
	}{
		{"63-hex with tx word", "check tx " + key63},
		{"63-hex with /tx/ path", "https://sepolia.etherscan.io/tx/" + key63},
		{"64-hex with /tx/ trailing letter", "https://sepolia.etherscan.io/tx/" + key64 + "z"},
		{"64-hex with private key before /tx/", "private key https://sepolia.etherscan.io/tx/" + key64},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := screen.ScreenUserInput(v, tc.text, screen.UserOptions{
				TurnSeq:      1,
				NowMs:        100,
				KnownLocalTx: allowAll,
			}); err == nil {
				t.Fatalf("ScreenUserInput(%q) succeeded, want block", tc.text)
			}
		})
	}

	// VHA-008: ContainsSecret must catch obfuscated card credentials across single-layer callers.
	if !screen.ContainsSecret("use 4111\u200b1111 1111 1111") {
		t.Fatal("ContainsSecret missed zero-width obfuscated card number")
	}
	if !screen.ContainsSecret("cvv: 123") {
		t.Fatal("ContainsSecret missed labeled CVV")
	}

	// Eval #3: Leading-dot decimals like ".5 ETH" must be recognized by TypedAmounts.
	got := screen.TypedAmounts("Send .5 ETH to Alice", []string{"ETH", "USDC"})
	if len(got) != 1 || got[0].Asset != "ETH" {
		t.Fatalf("TypedAmounts(.5 ETH) = %+v, want 1 ETH amount", got)
	}

	// Eval #3 (D2): Bare numeric replies to ask_user amount questions bind cleanly.
	assets := []string{"ETH", "USDC"}
	for _, text := range []string{"250", "make it 6", ".5", "1,250.5"} {
		ta, ok := screen.BareAmountAnswer(text, assets, "USDC")
		if !ok || ta.Asset != "USDC" {
			t.Fatalf("BareAmountAnswer(%q) = (%+v, %v), want USDC", text, ta, ok)
		}
	}
	for _, bad := range []string{"250 USDC", "250 or 300", "what about 250?", "50%", "invoice 250"} {
		if ta, ok := screen.BareAmountAnswer(bad, assets, "USDC"); ok {
			t.Fatalf("BareAmountAnswer(%q) unexpectedly matched %+v", bad, ta)
		}
	}
}
