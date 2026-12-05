package screen

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"strings"
	"testing"

	"accesslayer/internal/privacy/vault"
)

func canaryHash(label string) string {
	digest := sha256.Sum256([]byte("offline wallet gate fixture " + label))
	return "0x" + hex.EncodeToString(digest[:])
}

// canaryPhrase derives a valid 12-word BIP-39 phrase from fixed entropy at test time.
func canaryPhrase(t *testing.T) (string, string) {
	t.Helper()
	data, err := os.ReadFile("../secret/wordlists/bip39-english.txt")
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Fields(string(data))
	entropy := sha256.Sum256([]byte("never fund wallet privacy regression fixtures"))
	check := sha256.Sum256(entropy[:16])
	bits := make([]byte, 132)
	for i := range 128 {
		bits[i] = (entropy[i/8] >> (7 - i%8)) & 1
	}
	for i := range 4 {
		bits[128+i] = (check[0] >> (7 - i)) & 1
	}
	var phrase []string
	for base := 0; base < len(bits); base += 11 {
		index := 0
		for _, bit := range bits[base : base+11] {
			index = index*2 + int(bit)
		}
		phrase = append(phrase, words[index])
	}
	return strings.Join(phrase, " "), strings.Join(phrase[:6], " ")
}

// TestExternalAndModelScreensCutFragmentsAndUntypedDigests covers the two cases the
// earlier gate let through from web, tool and model text: a six-word recovery phrase
// fragment, and an unknown 32-byte value that became a transaction handle. Model text keeps
// a six-word run, since a reply in plain words often holds one (spec 10.4), and still loses
// a full phrase.
func TestExternalAndModelScreensCutFragmentsAndUntypedDigests(t *testing.T) {
	phrase, fragment := canaryPhrase(t)
	digest := canaryHash("ambiguous digest")
	typed := canaryHash("typed receipt")
	knownTx := func(h string) (bool, error) { return h == typed, nil }
	cases := []struct {
		name, input, secret string
		knownTx             func(string) (bool, error)
		wantTx              bool
		// modelKeeps says that model text keeps the input unchanged.
		modelKeeps bool
	}{
		{"fragment", "First words: " + fragment, fragment, nil, false, true},
		{"untyped digest", "What about this transaction? " + digest, digest, nil, false, false},
		{"digest with other typed value", "What about this transaction? " + digest, digest, knownTx, false, false},
		{"typed receipt", "Explain this confirmed transaction " + typed, "", knownTx, true, false},
		{"escaped fragment", "First words: " + strings.ReplaceAll(fragment, " ", `\n`), strings.ReplaceAll(fragment, " ", `\n`), nil, false, true},
		{"escaped full phrase", "phrase: " + strings.ReplaceAll(phrase, " ", `\t`), strings.ReplaceAll(phrase, " ", `\t`)[:20], nil, false, false},
		{"escaped digest", "tx " + digest[:34] + `\n` + digest[34:], digest[2:34], knownTx, false, false},
		{"newline digest", "tx " + digest[:34] + "\n" + digest[34:], digest[2:34], knownTx, false, false},
		{"spaced digest", "tx " + digest[2:34] + " " + digest[34:], digest[34:], nil, false, false},
	}
	for _, tc := range cases {
		for _, src := range []string{"external", "model"} {
			v, _ := vault.New("c")
			var text string
			if src == "external" {
				res, err := ScreenExternalText(v, tc.input, ExternalOptions{TurnSeq: 1, KnownTx: tc.knownTx})
				if err != nil {
					t.Fatal(err)
				}
				text = res.Text
			} else {
				if tc.wantTx {
					continue // model text never carries typed provenance
				}
				res, err := ScreenModelOutput(v, tc.input, ModelOutputOptions{TurnSeq: 1})
				if err != nil {
					t.Fatal(err)
				}
				if tc.modelKeeps {
					if res.Text != tc.input {
						t.Errorf("%s/model: %q became %q", tc.name, tc.input, res.Text)
					}
					continue
				}
				text = res.Text
			}
			if tc.secret != "" && strings.Contains(strings.ToLower(text), strings.ToLower(tc.secret)) {
				t.Errorf("%s/%s: secret visible in %q", tc.name, src, text)
			}
			hasTx := false
			for _, e := range v.Snapshot().Entries {
				hasTx = hasTx || e.Kind == vault.KindTx
				if tc.secret != "" && strings.Contains(strings.ToLower(e.CanonicalValue), strings.ToLower(tc.secret)) {
					t.Errorf("%s/%s: secret stored in the vault as %s", tc.name, src, e.Handle)
				}
			}
			if hasTx != tc.wantTx {
				t.Errorf("%s/%s: transaction handle issued = %v, want %v (%q)", tc.name, src, hasTx, tc.wantTx, text)
			}
		}
	}
}

func TestUserScreenBlocksEscapedRecoveryPhrase(t *testing.T) {
	phrase, _ := canaryPhrase(t)
	v, _ := vault.New("c")
	_, err := ScreenUserInput(v, "my words: "+strings.ReplaceAll(phrase, " ", `\n`), UserOptions{TurnSeq: 1})
	if err == nil {
		t.Fatal("an escaped recovery phrase passed the user screen")
	}
}

func TestUserScreenBlocksSplitDigest(t *testing.T) {
	d := canaryHash("ambiguous digest")
	v, _ := vault.New("c")
	if _, err := ScreenUserInput(v, "check "+d[:34]+" "+d[34:], UserOptions{TurnSeq: 1}); err == nil {
		t.Fatal("a split 32-byte value passed the user screen")
	}
	if _, err := ScreenUserInput(v, "order 12345678 and 87654321 cleared", UserOptions{TurnSeq: 1}); err != nil {
		t.Fatalf("short hex-like numbers were blocked: %v", err)
	}
}
