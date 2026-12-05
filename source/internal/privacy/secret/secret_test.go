package secret

import (
	"crypto/sha256"
	"encoding/hex"
	"math/big"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

// encodeBase58Check builds a valid Base58Check string for test vectors.
func encodeBase58Check(payload []byte) string {
	s1 := sha256.Sum256(payload)
	s2 := sha256.Sum256(s1[:])
	full := append(append([]byte(nil), payload...), s2[:4]...)
	n := new(big.Int).SetBytes(full)
	base := big.NewInt(58)
	mod := new(big.Int)
	var out []byte
	for n.Sign() > 0 {
		n.DivMod(n, base, mod)
		out = append(out, base58Alphabet[mod.Int64()])
	}
	for _, b := range full {
		if b != 0 {
			break
		}
		out = append(out, '1')
	}
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return string(out)
}

func makeSyntheticWIF(t *testing.T) string {
	t.Helper()
	payload := make([]byte, 34)
	payload[0] = 0x80
	for i := 1; i <= 32; i++ {
		payload[i] = byte(i)
	}
	payload[33] = 0x01
	return encodeBase58Check(payload)
}

func makeSyntheticExtKey(version [4]byte) string {
	payload := make([]byte, 78)
	copy(payload[:4], version[:])
	for i := 4; i < 78; i++ {
		payload[i] = byte((i*17 + 3) & 0xff)
	}
	return encodeBase58Check(payload)
}

func TestFindCoreCryptographicSecretsAndNilKnownSafety(t *testing.T) {
	// Well-known BIP-39 test vector (valid checksum).
	bip39Phrase := "abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	fs := Find("my phrase is "+bip39Phrase, nil)
	if len(fs) == 0 || fs[0].Kind != SeedPhrase || !fs[0].Certain {
		t.Fatalf("expected certain SeedPhrase finding, got %+v", fs)
	}

	// Confusable Cyrillic 'а' (\u0430) and zero-width space inside BIP-39 phrase.
	obfuscatedPhrase := "\u0430b\u200bandon abandon abandon abandon abandon abandon abandon abandon abandon abandon abandon about"
	if fs := Find(obfuscatedPhrase, nil); len(fs) == 0 || fs[0].Kind != SeedPhrase {
		t.Fatalf("expected obfuscated BIP-39 phrase to be detected, got %+v", fs)
	}

	// SLIP-39 synthetic 20-word share (all valid SLIP-39 words).
	slipShare := "academic acid acne acquire acrobat activity actress adapt adequate adjust admit adult advance advice aerial affair afraid again agency agree"
	if fs := Find(slipShare, nil); len(fs) == 0 || fs[0].Kind != SLIP39Share {
		t.Fatalf("expected SLIP39Share finding, got %+v", fs)
	}

	// 64-hex private key with nil Known MUST NOT panic.
	privHex := "0x0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	fs = Find("check "+privHex, nil)
	if len(fs) != 1 || fs[0].Kind != UnclearHex {
		t.Fatalf("expected UnclearHex with nil Known, got %+v", fs)
	}

	// Same 64-hex labeled as tx hash is allowed when unknown, but blocked as PrivateKey when Known matches its derived address!
	rawBytes, _ := hex.DecodeString(strings.TrimPrefix(privHex, "0x"))
	ecdsaKey, err := crypto.ToECDSA(rawBytes)
	if err != nil {
		t.Fatalf("ToECDSA: %v", err)
	}
	derivedAddr := crypto.PubkeyToAddress(ecdsaKey.PublicKey)

	if fs := Find("transaction "+privHex, nil); len(fs) != 0 {
		t.Fatalf("expected tx-context hash to be allowed with nil Known, got %+v", fs)
	}
	if fs := Find("transaction "+privHex, func(a common.Address) bool { return a == derivedAddr }); len(fs) != 1 || fs[0].Kind != PrivateKey {
		t.Fatalf("expected Known derived address to override tx context as PrivateKey, got %+v", fs)
	}
	if fs := Find("my private key "+privHex, nil); len(fs) == 0 || fs[0].Kind != PrivateKey {
		t.Fatalf("expected PrivateKey near key word, got %+v", fs)
	}

	// Base58Check WIF, xprv, xpub (including line-wrapped WIF).
	wif := makeSyntheticWIF(t)
	if fs := Find("backup "+wif[:25]+"\n"+wif[25:], nil); len(fs) != 1 || fs[0].Kind != WIF {
		t.Fatalf("expected line-wrapped WIF finding, got %+v", fs)
	}
	xprv := makeSyntheticExtKey([4]byte{0x04, 0x88, 0xad, 0xe4})
	if !strings.HasPrefix(xprv, "xprv") {
		t.Fatalf("unexpected synthetic xprv prefix: %s", xprv[:4])
	}
	if fs := Find(xprv, nil); len(fs) != 1 || fs[0].Kind != ExtendedPrivate {
		t.Fatalf("expected ExtendedPrivate finding, got %+v", fs)
	}
	xpub := makeSyntheticExtKey([4]byte{0x04, 0x88, 0xb2, 0x1e})
	if !strings.HasPrefix(xpub, "xpub") {
		t.Fatalf("unexpected synthetic xpub prefix: %s", xpub[:4])
	}
	if fs := Find(xpub, nil); len(fs) != 1 || fs[0].Kind != ExtendedPublic {
		t.Fatalf("expected ExtendedPublic finding, got %+v", fs)
	}

	// Keystore JSON (complete and truncated).
	ks := `{"version":3,"crypto":{"ciphertext":"abc123","kdf":"scrypt","kdfparams":{"n":262144}}}`
	if fs := Find("here is my keystore "+ks, nil); len(fs) == 0 || fs[0].Kind != Keystore {
		t.Fatalf("expected Keystore finding, got %+v", fs)
	}
	ksTrunc := `{"crypto":{"ciphertext":"abc123","kdf":"pbkdf2"`
	if fs := Find(ksTrunc, nil); len(fs) == 0 || fs[0].Kind != Keystore {
		t.Fatalf("expected truncated Keystore finding, got %+v", fs)
	}

	// PEM private key (complete and truncated).
	pemComplete := "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC\n-----END PRIVATE KEY-----"
	if fs := Find(pemComplete, nil); len(fs) != 1 || fs[0].Kind != PrivateKey {
		t.Fatalf("expected complete PEM PrivateKey finding, got %+v", fs)
	}
	pemTrunc := "-----BEGIN EC PRIVATE KEY-----\nMHcCAQEEIPartialBodyWithoutEnd"
	if fs := Find(pemTrunc, nil); len(fs) != 1 || fs[0].Kind != PrivateKey {
		t.Fatalf("expected truncated PEM PrivateKey finding, got %+v", fs)
	}
}

func TestHoldHalfPhraseAndOrdinaryProse(t *testing.T) {
	if !Hold("abandon ability able about above absent") {
		t.Fatal("expected 6-word BIP-39 fragment to trigger Hold")
	}
	safePrompts := []string{
		"hi whats my wallet address",
		"How does Ethereum Sepolia gas pricing work?",
		"Can you explain EIP-1559 base fees and priority fees in simple terms?",
		"What is the difference between an EOA and a smart contract wallet?",
		"Can I connect any MetaMask account to a local Anvil node?",
		"Please summarize how EIP-1898 canonical block hash pinning works.",
	}
	for _, p := range safePrompts {
		if Hold(p) {
			t.Fatalf("unexpected Hold true on ordinary prompt: %q", p)
		}
		if fs := Find(p, nil); len(fs) != 0 {
			t.Fatalf("unexpected Find match on ordinary prompt %q: %+v", p, fs)
		}
	}
}

func TestAPIKeysAndLabeledSecrets(t *testing.T) {
	positives := []struct {
		name string
		text string
		kind SecretKind
	}{
		{"openrouter_key", "key sk-or-v1-0123456789abcdef0123456789abcdef", APIKey},
		{"openai_proj_key", "using sk-proj-AbCdEfGhIjKlMnOpQrStUvWxYz012345", APIKey},
		{"groq_key", "gsk_0123456789abcdefghijklmnop", APIKey},
		{"github_pat", "token ghp_0123456789abcdefghij0123456789abcd", APIKey},
		{"aws_key", "aws AKIAIOSFODNN7EXAMPLE", APIKey},
		{"google_key", "AIzaSyD-0123456789abcdef0123456789abcde", APIKey},
		{"bearer_token", "Authorization: Bearer eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9", APIKey},
		{"basic_auth_url", "https://alice:SuperSecret99@rpc.example.com/v1", APIKey},
		{"keyed_query_url", "https://rpc.example.com/v1?api_key=MYSECRETKEYVALUE99", APIKey},
		{"keyed_alchemy_url", "https://eth-sepolia.g.alchemy.com/v2/AbCdEfGhIjKlMnOpQr12", APIKey},
		{"labeled_password_colon", "password: hunter2", LabeledSecret},
		{"labeled_apikey_eq", "API_KEY=supersecretvalue", LabeledSecret},
		{"labeled_secret_is", "my password is MySecret99", LabeledSecret},
		{"labeled_quoted", `passphrase: "my_secret_wallet_pass"`, LabeledSecret},
		{"labeled_inline_token", "api_key: tok_live_9876543210 (do not share)", LabeledSecret},
		{"variation_selector_apikey", "sk-or\uFE0F-v1-0123456789abcdef0123456789abcdef", APIKey},
		{"variation_selector_labeled", "pass\uFE0Fword: MySecret99", LabeledSecret},
		{"variation_selector_pem", "-----BEGIN PRIVATE\uFE0F KEY-----\nMIIEvQIBADAN\n-----END PRIVATE KEY-----", PrivateKey},
		{"variation_selector_keystore", `{"crypto":{"cipher` + "\uFE0F" + `text":"abc123","kdf":"scrypt"}}`, Keystore},
		{"variation_selector_wif", func() string { w := makeSyntheticWIF(t); return w[:10] + "\uFE0F" + w[10:] }(), WIF},
	}
	for _, tc := range positives {
		t.Run(tc.name, func(t *testing.T) {
			fs := Find(tc.text, nil)
			if len(fs) == 0 {
				t.Fatalf("expected finding for %q, got none", tc.text)
			}
			foundKind := false
			for _, f := range fs {
				if f.Kind == tc.kind {
					foundKind = true
					break
				}
			}
			if !foundKind {
				t.Fatalf("expected kind %s for %q, got %+v", tc.kind, tc.text, fs)
			}
		})
	}

	// Ordinary educational chat about keys/passwords MUST NOT false-positive.
	negatives := []string{
		"What is a private key?",
		"A private key is a 256-bit number used to sign transactions.",
		"A private key is 256-bit and should stay offline.",
		"Your password is never sent to our servers.",
		"My API key is missing from Settings.",
		"My API key is unavailable right now.",
		"Private Key: Never share this with anyone.",
		"Private Key: A 256-bit secret number used to sign Ethereum transactions.",
		"API Key: An authentication credential provided by your model host.",
		"Seed Phrase: A 12-word or 24-word backup phrase for non-custodial wallets.",
		"This could be called 'Private Key,' 'Address,' 'Wallet Address,' or similar.",
		"Set api_key: <your-api-key> or password: [REDACTED] in the example config.",
		`Status api_key: "disabled", password: "required", token: "your api key".`,
		"Use Authorization: Bearer <your-token> when calling the API.",
	}
	for _, text := range negatives {
		if fs := Find(text, nil); len(fs) != 0 {
			t.Fatalf("false positive on educational prose %q: %+v", text, fs)
		}
	}
}

func TestHoldAndRedactReplyAllowOrdinaryWalletProse(t *testing.T) {
	allowedPrompts := []string{
		"Okay, go ahead and prepare that draft now.",
		"Wait, hold on, cancel that draft now.",
		"Just use the same address again for this transfer.",
		"Never mind, cancel that and start over now.",
		"Review the draft first, then confirm and submit.",
	}
	for _, p := range allowedPrompts {
		if Hold(p) {
			t.Errorf("Hold(%q) = true, want false", p)
		}
	}
	// Real half-phrases (90%+ list words) and 6-word runs still trigger Hold.
	for _, held := range []string{
		"abandon ability able about above absent",
		"abandon ability able about above absent absorb abstract absurd xqzv",
		"Your note reads: abandon ability able about above absent.",
	} {
		if !Hold(held) {
			t.Errorf("Hold(%q) = false, want true", held)
		}
	}

	reply := "Always check the address and verify the balance before you confirm a transfer or approve a token spend."
	if out, fs := RedactReply(reply, nil); out != reply || len(fs) != 0 {
		t.Errorf("RedactReply falsely altered reply: %q (%+v)", out, fs)
	}
	// Numbered 10/12 phrase fragments (including digit-glued and BIP-39 label words) stay caught.
	for _, frag := range []string{
		"1. abandon 2. ability 3. able 4. about 5. above xqzv 6. absent 7. absorb 8. abstract 9. absurd 10. abuse kplw",
		"1abandon 2ability 3able 4about 5above xqzv 6absent 7absorb 8abstract 9absurd 10abuse kplw",
		"1. abandon 2. ability 3. able 4. about 5. above xqzv 6. number 7. word 8. item 9. abstract 10. absurd kplw",
	} {
		if !Hold(frag) {
			t.Errorf("Hold missed fragment %q", frag)
		}
		if out, fs := RedactReply(frag, nil); len(fs) == 0 || strings.Contains(out, "abstract") {
			t.Errorf("RedactReply missed fragment %q: %q (%+v)", frag, out, fs)
		}
	}
}

func TestQueryParamsAndLabeledTechIdentifiersNotFalsePositives(t *testing.T) {
	allowed := []string{
		"Look at https://app.uniswap.org/swap?token=wrapped-ether",
		"Check https://etherscan.io/token/0x123?token=0xA0b86991c6218b36c1d19D4a2e9Eb0cE3606eB48",
		"Open https://defillama.com/yields?token=USDC-WETH-3000",
		"Read https://docs.example.org/guide?key=getting-started",
		"Note about API key: OpenRouter requires one.",
		"My signing key: MetaMask handles signing.",
		"signing key: secp256k1",
		"private key: BIP-32/BIP-39",
		"access token: OAuth2/PKCE",
		"private key: 0x-prefixed",
		"Private key: non-custodial-only.",
	}
	for _, text := range allowed {
		if fs := Find(text, nil); len(fs) != 0 {
			t.Errorf("Find(%q) false positive: %+v", text, fs)
		}
	}

	blocked := []struct {
		text string
		kind SecretKind
	}{
		{"https://rpc.example.com/v1?token=AbCdEfGh123456", APIKey},
		{"https://rpc.example.com/v1?secret=wrapped-ether-secret", APIKey},
		{"https://rpc.example.com/v1?api_key=wrapped-ether-secret", APIKey},
		{"https://api.example.com/v1?token=AbCdEfGhIj-KlMnOpQrSt", APIKey},
		{"https://api.example.com/v1?key=aBcDeFgHiJ-kLmNoPqRsT-v2", APIKey},
		{"https://api.example.com/v1?key=ABCDEFGHIJKLMNOPQRSTUVWX", APIKey},
		{"https://api.example.com/v1?token=9182736450192837", APIKey},
		{"https://api.example.com/v1?key=qwertzuiopasdfghjkl", APIKey},
		{"https://api.example.com/v1?token=correct-horse-battery-staple", APIKey},
		{"https://api.example.com/v1?token=SecretAccessvalue", APIKey},
		{"Bearer alpha-bravo-charlies", APIKey},
		{"Bearer SupersecretTokenvalue", APIKey},
		{"passphrase: correct-horse-battery-staple", LabeledSecret},
		{"my password is correct-horse-battery-staple", LabeledSecret},
		{"secret_key: alpha-bravo-charlie-delta-echo", LabeledSecret},
		{"my password is CorrectHorse", LabeledSecret},
		{"password: SecretVault", LabeledSecret},
		{"api_key: SecretToken", LabeledSecret},
		{"api_key: AbCdEfGhIjKl", LabeledSecret},
		{"api_key: mySecretKey", LabeledSecret},
		{"API_KEY=OpenRouter", LabeledSecret},
	}
	for _, tc := range blocked {
		fs := Find(tc.text, nil)
		if len(fs) == 0 || fs[0].Kind != tc.kind {
			t.Errorf("Find(%q) = %+v, want kind %s", tc.text, fs, tc.kind)
		}
	}
}

func TestFindAddresses(t *testing.T) {
	addr := "0x71C7656EC7ab88b098defB751B7401B5f6d8976F"
	zero := "0x0000000000000000000000000000000000000000"
	dead := "0x000000000000000000000000000000000000dEaD"

	positives := []struct {
		name string
		text string
	}{
		{"standard_checksum", "Check balance for " + addr + " please"},
		{"zero_address", "Burn to " + zero},
		{"dead_address", "Target " + dead},
		{"unprefixed_40hex", "address 71C7656EC7ab88b098defB751B7401B5f6d8976F on sepolia"},
		{"fullwidth_0x", "Check \uff10\uff58\uff17\uff11C7656EC7ab88b098defB751B7401B5f6d8976F"},
		{"cyrillic_confusable", "Send to 0\u044571\u04217656\u0415\u04217\u0430b88b098d\u0435f\u0412751\u04127401\u04125f6d8976F"},
		{"zero_width_space", "0x71\u200bC7656EC7ab88b098defB751B7401B5f6d8976F"},
		{"combining_mark_in_prefix", "0\u0301x\u030171C7656EC7ab88b098defB751B7401B5f6d8976F"},
		{"grouped_with_spaces", "0x71C7 656E C7ab 88b0 98de fB75 1B74 01B5 f6d8 976F"},
		{"line_wrapped", "0x71C7656EC7ab88b098de\nfB751B7401B5f6d8976F"},
		{"uneven_prefixed_split", "0x71C7656E-C7ab88b098defB751B7401B5f6d8976F"},
		{"explorer_url", "https://sepolia.etherscan.io/address/" + addr},
	}
	for _, tc := range positives {
		t.Run(tc.name, func(t *testing.T) {
			fs := FindAddresses(tc.text)
			if len(fs) == 0 || fs[0].Kind != AddressLiteral {
				t.Fatalf("expected AddressLiteral for %q, got %+v", tc.text, fs)
			}
		})
	}

	negatives := []struct {
		name string
		text string
	}{
		{"tx_hash_64hex", "tx 0x0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"},
		{"short_hex", "selector 0x70a08231 and value 0xdeadbeef"},
		{"decimal_40_digits", "number 1234567890123456789012345678901234567890"},
		{"embedded_in_word", "token z71C7656EC7ab88b098defB751B7401B5f6d8976Fq end"},
		{"hex_letter_english_prose", "dad added a dead beaded facade bed feed cafe babe"},
		{"ordinary_sentence", "Ethereum addresses are 20 bytes long and start with 0x."},
	}
	for _, tc := range negatives {
		t.Run("neg_"+tc.name, func(t *testing.T) {
			if fs := FindAddresses(tc.text); len(fs) != 0 {
				t.Fatalf("unexpected AddressLiteral match for %q: %+v", tc.text, fs)
			}
		})
	}
}

func TestRedactSecretsPreservesExampleAddressesAndProse(t *testing.T) {
	example := "An example address is 0x71C7656EC7ab88b098defB751B7401B5f6d8976F. Keep your key safe."
	out, fs := RedactSecrets(example, nil)
	if len(fs) != 0 || out != example {
		t.Fatalf("expected RedactSecrets to preserve example address unchanged, got %q (%+v)", out, fs)
	}

	withSecret := "Address 0x71C7656EC7ab88b098defB751B7401B5f6d8976F leaked sk-or-v1-0123456789abcdef0123456789abcdef here."
	out, fs = RedactSecrets(withSecret, nil)
	if len(fs) == 0 {
		t.Fatal("expected secret to be redacted")
	}
	if strings.Contains(out, "sk-or-v1-") {
		t.Fatalf("secret leaked after RedactSecrets: %q", out)
	}
	if !strings.Contains(out, "0x71C7656EC7ab88b098defB751B7401B5f6d8976F") {
		t.Fatalf("example address was unexpectedly stripped by RedactSecrets: %q", out)
	}
}

// Two UUIDs side by side hold exactly 64 hex digits in uneven pieces, split by dashes; they are
// IDs, not a private key, so the uneven join for keys must not take them (TOB-32 review).
func TestTwoUUIDsAreNotAKey(t *testing.T) {
	for _, text := range []string{
		"request 550e8400-e29b-41d4-a716-446655440000 6ba7b810-9dad-11d1-80b4-00c04fd430c8 done",
		"ids:\n550e8400-e29b-41d4-a716-446655440000\n6ba7b810-9dad-11d1-80b4-00c04fd430c8",
	} {
		for _, f := range Find(text, nil) {
			if f.Kind == PrivateKey || f.Kind == UnclearHex {
				t.Errorf("%q: UUIDs found as %s", text, f.Kind)
			}
		}
	}
}

// A 64-hex value split across multiple pieces or bridged with invisible runes is never
// excused by nearby tx words (TOB-32 review).
func TestSplitKeyNearTxWordIsStillFlagged(t *testing.T) {
	key := "4c0883a69102937d6231471b5dbb6204fe5129617082792ae468d01a3f362318"
	for name, text := range map[string]string{
		"4x16":     "tx " + key[:16] + " " + key[16:32] + " " + key[32:48] + " " + key[48:],
		"20/24/20": "tx " + key[:20] + " " + key[20:44] + " " + key[44:],
		"bridged":  "tx 0x" + key[:12] + "\u200b" + key[12:],
	} {
		t.Run(name, func(t *testing.T) {
			fs := Find(text, nil)
			if len(fs) == 0 || (fs[0].Kind != UnclearHex && fs[0].Kind != PrivateKey) {
				t.Fatalf("%q: expected UnclearHex/PrivateKey, got %+v", text, fs)
			}
		})
	}
}
