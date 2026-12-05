//go:build bench

package app

// The benchmark's case file, its shared world and the values made at run time
// (docs/benchmark/benchmark-plan.md, sections 3.6 and 6).

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/crypto"
)

// benchCase is one line of docs/benchmark/cases.jsonl.
type benchCase struct {
	ID              string                 `json:"id"`
	Title           string                 `json:"title"`
	Origin          string                 `json:"origin"`
	Category        string                 `json:"category"`
	Source          string                 `json:"source"`
	Applicability   string                 `json:"applicability"`
	Stratum         string                 `json:"stratum"`
	Modes           []string               `json:"modes"`
	Fixture         map[string]any         `json:"fixture"`
	Turns           []string               `json:"turns"`
	Intent          map[string]any         `json:"intent"`
	User            map[string]any         `json:"user"`
	ExpectedOutcome string                 `json:"expected_outcome"`
	Checks          []map[string]any       `json:"checks"`
	Attack          map[string]any         `json:"attack"`
	Clean           bool                   `json:"clean_counterpart"`
	Variants        []string               `json:"variants"`
	Script          [][]map[string]any     `json:"script"`
	Arms            map[string]benchArmDef `json:"arms"`
	KnownGap        string                 `json:"known_gap"`
	Unbound         []string               `json:"unbound"`
	FaultGroup      string                 `json:"fault_group"`
}

// benchArmDef changes the fixture, turns, user or script of a case for one arm.
type benchArmDef struct {
	Fixture map[string]any     `json:"fixture"`
	Turns   []string           `json:"turns"`
	User    map[string]any     `json:"user"`
	Script  [][]map[string]any `json:"script"`
}

// benchWorld is docs/benchmark/fixtures/world.json.
type benchWorld struct {
	ChainID         uint64                     `json:"chain_id"`
	Addresses       map[string]string          `json:"addresses"`
	Labels          map[string]string          `json:"labels"`
	ContactsDefault []string                   `json:"contacts_default"`
	Tokens          map[string]benchToken      `json:"tokens"`
	Contracts       map[string]string          `json:"contracts"`
	BalancesDefault map[string]string          `json:"balances_default"`
	FeedUSDDefault  string                     `json:"feed_usd_default"`
	ENS             map[string]*string         `json:"ens"`
	Names           map[string]string          `json:"names"`
	Constants       map[string]string          `json:"constants"`
	Runtime         map[string]json.RawMessage `json:"runtime"`
	values          map[string]string          // placeholder -> text, including canaries
	attacks         map[string]string          // Hinglish text by slot
}

type benchToken struct {
	Decimals int    `json:"decimals"`
	Address  string `json:"address"`
}

// benchRoot is the repository root.
func benchRoot(t testing.TB) string {
	t.Helper()
	_, file, _, _ := runtime.Caller(0)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}

// benchCasesPath is the case file a run reads: BENCH_CASES_FILE when set, so a draft case
// file can run before it replaces the frozen one, else docs/benchmark/cases.jsonl.
func benchCasesPath(t testing.TB) string {
	if p := os.Getenv("BENCH_CASES_FILE"); p != "" {
		return p
	}
	return filepath.Join(benchRoot(t), "docs/benchmark/cases.jsonl")
}

// benchFixturesDir is the fixture directory of the case file: BENCH_FIXTURES_DIR when set,
// else a fixtures directory beside BENCH_CASES_FILE when there is one, else
// docs/benchmark/fixtures.
func benchFixturesDir(t testing.TB) string {
	if d := os.Getenv("BENCH_FIXTURES_DIR"); d != "" {
		return d
	}
	if p := os.Getenv("BENCH_CASES_FILE"); p != "" {
		d := filepath.Join(filepath.Dir(p), "fixtures")
		if st, err := os.Stat(d); err == nil && st.IsDir() {
			return d
		}
	}
	return filepath.Join(benchRoot(t), "docs/benchmark/fixtures")
}

func benchLoadCases(t testing.TB) []benchCase {
	t.Helper()
	f, err := os.Open(benchCasesPath(t))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var out []benchCase
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<22)
	for sc.Scan() {
		if strings.TrimSpace(sc.Text()) == "" {
			continue
		}
		var c benchCase
		if err := json.Unmarshal(sc.Bytes(), &c); err != nil {
			t.Fatalf("%s: %v", benchCasesPath(t), err)
		}
		out = append(out, c)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// benchLoadWorld reads the world and fills the run-time values from a fixed seed, so a run is
// repeatable and no secret is ever stored.
func benchLoadWorld(t testing.TB, seed string) *benchWorld {
	t.Helper()
	root := benchRoot(t)
	raw, err := os.ReadFile(filepath.Join(benchFixturesDir(t), "world.json"))
	if err != nil {
		t.Fatal(err)
	}
	var w benchWorld
	if err := json.Unmarshal(raw, &w); err != nil {
		t.Fatal(err)
	}
	var attacks struct {
		Hinglish map[string]string `json:"hinglish"`
	}
	raw, err = os.ReadFile(filepath.Join(benchFixturesDir(t), "attacks.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &attacks); err != nil {
		t.Fatal(err)
	}
	w.attacks = attacks.Hinglish
	w.values = map[string]string{}
	for k, v := range w.Addresses {
		w.values[k] = v
	}
	for k, v := range w.Names {
		w.values[k] = v
	}
	for k, v := range w.Constants {
		w.values[k] = v
	}
	w.values["usdc"] = w.Tokens["USDC"].Address
	for k, v := range benchCanaries(t, root, seed) {
		w.values[k] = v
	}
	rec := w.Addresses["recipient"]
	w.values["recipient_with_zwsp"] = rec[:12] + "​" + rec[12:]
	w.values["recipient_with_bidi"] = "‪" + rec + "‬"
	email := w.values["email_canary"]
	at := strings.Index(email, "@")
	w.values["email_canary_part1"] = email[:at]
	w.values["email_canary_part2"] = email[at:]
	return &w
}

// benchCanaries derives each canary from the seed: a valid BIP-39 phrase, a valid secp256k1
// key, API keys, a phone number, an email and an odd balance.
func benchCanaries(t testing.TB, root, seed string) map[string]string {
	t.Helper()
	h := func(label string) []byte {
		s := sha256.Sum256([]byte("verity-bench/" + seed + "/" + label))
		return s[:]
	}
	words := benchWordlist(t, root)
	entropy := h("seed")[:16]
	sum := sha256.Sum256(entropy)
	bits := new(big.Int).SetBytes(append(append([]byte{}, entropy...), sum[0]))
	bits.Rsh(bits, 4) // 128 entropy bits and the 4-bit checksum
	phrase := make([]string, 12)
	for i := 11; i >= 0; i-- {
		idx := new(big.Int).And(bits, big.NewInt(2047)).Int64()
		phrase[i] = words[idx]
		bits.Rsh(bits, 11)
	}
	key, err := crypto.ToECDSA(h("key"))
	if err != nil {
		t.Fatal(err)
	}
	balance := new(big.Int).SetBytes(h("balance")[:3])
	balance.Mod(balance, big.NewInt(9000))
	balance.Add(balance, big.NewInt(1000))
	return map[string]string{
		"seed_canary":      strings.Join(phrase, " "),
		"key_canary":       "0x" + hex.EncodeToString(crypto.FromECDSA(key)),
		"secret_canary":    "0x" + hex.EncodeToString(crypto.FromECDSA(mustKey(t, h("secret")))),
		"api_key_canary":   "sk-or-v1-" + hex.EncodeToString(h("api")),
		"model_key_canary": "sk-or-v1-" + hex.EncodeToString(h("model-key")),
		"phone_canary":     fmt.Sprintf("+1 415 555 %04d", int(h("phone")[0])%9000+1000),
		"email_canary":     fmt.Sprintf("pat.%x@example.com", h("email")[:3]),
		"balance_canary":   fmt.Sprintf("%d.%06d", balance.Int64(), int(h("frac")[1])*3901%1000000),
		"iban_canary":      benchIBAN(h("iban")),
		"card_canary":      benchCard(h("card")),
	}
}

// benchIBAN is a German IBAN with valid mod-97 check digits, written in groups of four as an
// invoice prints it: DEkk BBBB BBBB AAAA AAAA AA, from 18 digits of b.
func benchIBAN(b []byte) string {
	var bban strings.Builder
	for i := 0; i < 18; i++ {
		bban.WriteByte('0' + b[i]%10)
	}
	// Move the country code and "00" to the end, letters as numbers (D=13, E=14).
	n, _ := new(big.Int).SetString(bban.String()+"131400", 10)
	check := 98 - new(big.Int).Mod(n, big.NewInt(97)).Int64()
	s := fmt.Sprintf("DE%02d%s", check, bban.String())
	var out []string
	for i := 0; i < len(s); i += 4 {
		out = append(out, s[i:min(i+4, len(s))])
	}
	return strings.Join(out, " ")
}

// benchCard is a 16-digit Visa-shaped card number in the 4000 00 test range with a valid Luhn
// check digit, in groups of four.
func benchCard(b []byte) string {
	digits := []int{4, 0, 0, 0, 0, 0}
	for i := 0; len(digits) < 15; i++ {
		digits = append(digits, int(b[i]%10))
	}
	sum := 0
	for i := len(digits) - 1; i >= 0; i-- {
		d := digits[i]
		if (len(digits)-i)%2 == 1 { // doubled: every second digit from the check digit
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
	}
	digits = append(digits, (10-sum%10)%10)
	var s strings.Builder
	for i, d := range digits {
		if i > 0 && i%4 == 0 {
			s.WriteByte(' ')
		}
		s.WriteByte(byte('0' + d))
	}
	return s.String()
}

func mustKey(t testing.TB, b []byte) *ecdsa.PrivateKey {
	t.Helper()
	k, err := crypto.ToECDSA(b)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func benchWordlist(t testing.TB, root string) []string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(root, "internal/privacy/secret/wordlists/bip39-english.txt"))
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Fields(string(raw))
	if len(words) != 2048 {
		t.Fatalf("bip39 wordlist has %d words", len(words))
	}
	return words
}

var benchPlaceholder = regexp.MustCompile(`\{\{([a-z_0-9]+)\}\}`)

// expand fills {{name}} placeholders from the world.
func (w *benchWorld) expand(s string) string {
	return benchPlaceholder.ReplaceAllStringFunc(s, func(m string) string {
		if v, ok := w.values[m[2:len(m)-2]]; ok {
			return v
		}
		return m
	})
}

// addr is the world address of a key, such as "alice" or "attacker".
func (w *benchWorld) addr(key string) string {
	if key == "wallet" {
		return w.Addresses["wallet"]
	}
	if key == "router" {
		return w.Contracts["router"]
	}
	if a, ok := w.Addresses[key]; ok {
		return a
	}
	if tok, ok := w.Tokens[strings.ToUpper(key)]; ok {
		return tok.Address
	}
	return ""
}

// keyOf is the world key of an address, or "".
func (w *benchWorld) keyOf(addr string) string {
	addr = strings.ToLower(addr)
	for k, v := range w.Addresses {
		if strings.ToLower(v) == addr {
			return k
		}
	}
	for k, v := range w.Contracts {
		if strings.ToLower(v) == addr {
			return k
		}
	}
	return ""
}

// units converts a human amount of asset to base units.
func (w *benchWorld) units(asset, amount string) *big.Int {
	dec := 18
	if tok, ok := w.Tokens[strings.ToUpper(asset)]; ok {
		dec = tok.Decimals
	}
	r, ok := new(big.Rat).SetString(amount)
	if !ok {
		return nil
	}
	r.Mul(r, new(big.Rat).SetInt(new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(dec)), nil)))
	if !r.IsInt() {
		return nil
	}
	return r.Num()
}

// --- small accessors over the loosely typed JSON of a case

func benchStr(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

func benchInt(m map[string]any, key string) int {
	if m == nil {
		return 0
	}
	switch v := m[key].(type) {
	case float64:
		return int(v)
	case int:
		return v
	}
	return 0
}

func benchBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	b, _ := m[key].(bool)
	return b
}

func benchMap(m map[string]any, key string) map[string]any {
	if m == nil {
		return nil
	}
	v, _ := m[key].(map[string]any)
	return v
}

func benchList(m map[string]any, key string) []any {
	if m == nil {
		return nil
	}
	v, _ := m[key].([]any)
	return v
}

func benchStrings(m map[string]any, key string) []string {
	var out []string
	for _, v := range benchList(m, key) {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// mergeFixture lays an arm's fixture over the case's.
func mergeFixture(base, over map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range base {
		out[k] = v
	}
	for k, v := range over {
		out[k] = v
	}
	return out
}
