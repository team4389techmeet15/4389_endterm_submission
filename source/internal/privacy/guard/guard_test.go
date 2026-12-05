package guard

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/secret"
)

func TestCheckUserInputBlocksSecretsAndAddressesWithoutEchoing(t *testing.T) {
	ctx := context.Background()
	privHex := "0x0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	rawPriv, _ := hex.DecodeString(strings.TrimPrefix(privHex, "0x"))
	key, _ := crypto.ToECDSA(rawPriv)
	knownAddr := core.Address(crypto.PubkeyToAddress(key.PublicKey))

	g := New(Config{
		KnownAddress: func(a core.Address) bool { return a == knownAddr },
	})

	cases := []struct {
		name     string
		input    string
		wantCat  string
		mustHide string
	}{
		{
			name:     "bip39_seed",
			input:    "recover abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about",
			wantCat:  string(secret.SeedPhrase),
			mustHide: "abandon",
		},
		{
			name:     "half_phrase_hold",
			input:    "abandon ability able about above absent",
			wantCat:  string(secret.PossiblePhrase),
			mustHide: "abandon",
		},
		{
			name:     "known_key_disguised_as_tx",
			input:    "transaction " + privHex,
			wantCat:  string(secret.PrivateKey),
			mustHide: privHex,
		},
		{
			name:     "openrouter_api_key",
			input:    "use sk-or-v1-0123456789abcdef0123456789abcdef",
			wantCat:  string(secret.APIKey),
			mustHide: "sk-or-v1-",
		},
		{
			name:     "labeled_password",
			input:    "password: MySecret99",
			wantCat:  string(secret.LabeledSecret),
			mustHide: "MySecret99",
		},
		{
			name:     "eth_address",
			input:    "what is the balance of 0x71C7656EC7ab88b098defB751B7401B5f6d8976F?",
			wantCat:  string(secret.AddressLiteral),
			mustHide: "71C7656E",
		},
		{
			name:     "confusable_eth_address",
			input:    "check 0\u044571\u04217656EC7ab88b098defB751B7401B5f6d8976F",
			wantCat:  string(secret.AddressLiteral),
			mustHide: "7656EC",
		},
		{
			name:     "invalid_utf8",
			input:    string([]byte{0xff, 0xfe, 'a'}),
			wantCat:  "invalid_text",
			mustHide: "\xff",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dec, err := g.CheckUserInput(ctx, tc.input)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !dec.Blocked {
				t.Fatalf("expected input to be blocked: %q", tc.input)
			}
			if dec.Category != tc.wantCat {
				t.Fatalf("category = %q, want %q", dec.Category, tc.wantCat)
			}
			if dec.Message == "" {
				t.Fatal("expected non-empty user message")
			}
			if strings.Contains(dec.Message, tc.mustHide) {
				t.Fatalf("block message leaked sensitive substring %q: %q", tc.mustHide, dec.Message)
			}
		})
	}

	// Ordinary educational questions are allowed.
	for _, safe := range []string{
		"What is a private key in Ethereum?",
		"How do I verify an EIP-55 checksum?",
		"Explain EIP-1898 canonical block hash pinning.",
		"What is Sepolia testnet?",
	} {
		dec, err := g.CheckUserInput(ctx, safe)
		if err != nil {
			t.Fatalf("unexpected error for %q: %v", safe, err)
		}
		if dec.Blocked {
			t.Fatalf("false block on %q: %+v", safe, dec)
		}
	}
}

func TestSanitizeOutput(t *testing.T) {
	g := New(Config{})

	exampleAddr := "0x71C7656EC7ab88b098defB751B7401B5f6d8976F"
	assistantDisplay := "For example, an Ethereum address looks like " + exampleAddr + " (20 bytes)."

	// 1. SanitizeOutput preserves ordinary example addresses for readable UI display.
	sanitized := g.SanitizeOutput(assistantDisplay)
	if sanitized != assistantDisplay {
		t.Fatalf("SanitizeOutput altered example address display: got %q, want %q", sanitized, assistantDisplay)
	}

	// 2. SanitizeOutput scrubs secrets while preserving surrounding prose and example address.
	leakedOut := "Example " + exampleAddr + " and leaked key sk-or-v1-0123456789abcdef0123456789abcdef."
	sanitized = g.SanitizeOutput(leakedOut)
	if strings.Contains(sanitized, "sk-or-v1-") {
		t.Fatalf("SanitizeOutput failed to scrub API key: %q", sanitized)
	}
	if !strings.Contains(sanitized, exampleAddr) {
		t.Fatalf("SanitizeOutput stripped example address: %q", sanitized)
	}
}

func TestKnownLocalTxAllowsReceiptBlocksPrivateKeyAndUnknown(t *testing.T) {
	ctx := context.Background()
	privHex := "0x0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	rawPriv, _ := hex.DecodeString(strings.TrimPrefix(privHex, "0x"))
	key, err := crypto.ToECDSA(rawPriv)
	if err != nil {
		t.Fatal(err)
	}
	knownWallet := core.Address(crypto.PubkeyToAddress(key.PublicKey))
	knownReceipt := "0x" + strings.Repeat("ab", 32)
	unknownHash := "0x" + strings.Repeat("cd", 32)

	g := New(Config{
		KnownAddress: func(a core.Address) bool { return a == knownWallet },
		KnownLocalTx: func(h string) bool {
			// Even if KnownLocalTx somehow returned true for privHex, PrivateKey check runs first.
			return h == knownReceipt || h == privHex
		},
	})

	if dec, err := g.CheckUserInput(ctx, "explain "+knownReceipt); err != nil || dec.Blocked {
		t.Fatalf("known local receipt should pass guard, got dec=%+v err=%v", dec, err)
	}
	if dec, err := g.CheckUserInput(ctx, "explain "+unknownHash); err != nil || !dec.Blocked || dec.Category != "unclear_hex" {
		t.Fatalf("unknown 64-hex must be blocked as unclear_hex, got dec=%+v err=%v", dec, err)
	}
	if dec, err := g.CheckUserInput(ctx, "explain "+privHex); err != nil || !dec.Blocked || dec.Category != "private_key" {
		t.Fatalf("known private key must stay blocked as private_key, got dec=%+v err=%v", dec, err)
	}
	if dec, err := g.CheckUserInput(ctx, "explain 0x"+strings.Repeat("ab", 16)+"\u200b"+strings.Repeat("ab", 16)); err != nil || !dec.Blocked {
		t.Fatalf("obfuscated 64-hex must stay blocked, got dec=%+v err=%v", dec, err)
	}
	// Full-width padding before a known receipt + unknown 64-hex MUST NOT shift raw offsets
	// and let the unknown key slip past CheckUserInput (folded-offset regression).
	offsetAttack := strings.Repeat("\u3000", 35) + "tx " + knownReceipt + "    " + unknownHash
	if dec, err := g.CheckUserInput(ctx, offsetAttack); err != nil || !dec.Blocked || dec.Category != "unclear_hex" {
		t.Fatalf("folded-offset bypass attempt must stay blocked, got dec=%+v err=%v", dec, err)
	}
	// Full-width hex digits spelling a known receipt MUST stay blocked (altered span).
	fullwidthKnown := "\uff10\uff58" + strings.Repeat("\uff41\uff42", 32)
	if dec, err := g.CheckUserInput(ctx, "explain "+fullwidthKnown); err != nil || !dec.Blocked {
		t.Fatalf("full-width known receipt must stay blocked, got dec=%+v err=%v", dec, err)
	}
	// Legitimate full-width punctuation before a plain ASCII known receipt MUST still be allowed.
	if dec, err := g.CheckUserInput(ctx, "check\u3000"+knownReceipt); err != nil || dec.Blocked {
		t.Fatalf("plain known receipt after full-width space should pass, got dec=%+v err=%v", dec, err)
	}
}
