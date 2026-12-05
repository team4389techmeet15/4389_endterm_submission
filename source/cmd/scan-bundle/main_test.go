package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func hasSurfaceAndRule(findings []Finding, surface, rule string) bool {
	for _, f := range findings {
		if (surface == "" || f.Surface == surface) && (rule == "" || f.Rule == rule) {
			return true
		}
	}
	return false
}

func TestScanBundleSelfTestPlantedIdentifyingPathsAndCleanBuild(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Mach-O/DWARF self-test targets darwin")
	}

	const plantedIdentity = "planted_identity_token_99117"

	// 1. Build a temporary Go binary INSIDE a directory containing the planted identifying path
	// WITHOUT -trimpath and WITHOUT -ldflags="-s -w" so DWARF (including compressed __zdebug_*
	// on macOS arm64) and raw strings both carry the planted path.
	plantedWorkDir := filepath.Join(t.TempDir(), plantedIdentity, "src")
	if err := os.MkdirAll(plantedWorkDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := os.WriteFile(filepath.Join(plantedWorkDir, "go.mod"), []byte("module plantedtest\n\ngo 1.26.5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	src := `package main
import "fmt"
func main() { fmt.Println("hello") }
`
	if err := os.WriteFile(filepath.Join(plantedWorkDir, "main.go"), []byte(src), 0o600); err != nil {
		t.Fatal(err)
	}

	untrimmedBin := filepath.Join(t.TempDir(), "untrimmed-bin")
	cmd := exec.Command("go", "build", "-trimpath=false", "-buildvcs=false", "-o", untrimmedBin, ".")
	cmd.Dir = plantedWorkDir
	cmd.Env = append(os.Environ(), "GOFLAGS=")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("go build (untrimmed): %v\n%s", err, string(out))
	}

	findings, err := Scan(Config{
		Target:          untrimmedBin,
		ExtraTerms:      []string{plantedIdentity},
		CheckHomePaths:  true,
		RequireTrimpath: true,
	})
	if err != nil {
		t.Fatalf("Scan(untrimmed): %v", err)
	}
	if !hasSurfaceAndRule(findings, "go_buildinfo", "missing_trimpath") {
		t.Fatalf("expected missing_trimpath finding on untrimmed binary, got %+v", findings)
	}
	if !hasSurfaceAndRule(findings, "macho_dwarf", "denylist_term_1") {
		t.Fatalf("expected macho_dwarf finding for planted identifying path, got %+v", findings)
	}
	// Verify the scanner NEVER prints the matched denylist term in Finding.String().
	for _, f := range findings {
		if strings.Contains(strings.ToLower(f.String()), strings.ToLower(plantedIdentity)) {
			t.Fatalf("Finding leaked matched denylist term: %s", f.String())
		}
	}

	// 2. Build the SAME source WITH -trimpath -buildvcs=false -ldflags="-s -w" and wrap in a clean .app bundle:
	// MUST pass with zero findings even with plantedIdentity in ExtraTerms!
	cleanApp := filepath.Join(t.TempDir(), "CleanApp.app")
	cleanBin := filepath.Join(cleanApp, "Contents", "MacOS", "cleanapp")
	if err := os.MkdirAll(filepath.Dir(cleanBin), 0o755); err != nil {
		t.Fatal(err)
	}
	cmdClean := exec.Command("go", "build", "-trimpath", "-buildvcs=false", "-ldflags=-s -w", "-o", cleanBin, ".")
	cmdClean.Dir = plantedWorkDir
	if out, err := cmdClean.CombinedOutput(); err != nil {
		t.Fatalf("go build (clean): %v\n%s", err, string(out))
	}
	cleanPlist := `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>CFBundleIdentifier</key><string>org.accesslayer.desktop</string></dict></plist>
`
	if err := os.WriteFile(filepath.Join(cleanApp, "Contents", "Info.plist"), []byte(cleanPlist), 0o600); err != nil {
		t.Fatal(err)
	}
	cleanFindings, err := Scan(Config{
		Target:          cleanApp,
		ExtraTerms:      []string{plantedIdentity},
		CheckHomePaths:  true,
		RequireTrimpath: true,
	})
	if err != nil {
		t.Fatalf("Scan(cleanApp): %v", err)
	}
	if len(cleanFindings) != 0 {
		t.Fatalf("expected 0 findings on clean trimmed .app bundle, got %+v", cleanFindings)
	}

	// 3. Plant identifying text inside Info.plist and a frontend asset with sourceMappingURL -> MUST catch both.
	if err := os.WriteFile(
		filepath.Join(cleanApp, "Contents", "Info.plist"),
		[]byte(cleanPlist+"<!-- /Users/leakeddev/repo "+plantedIdentity+" -->"),
		0o600,
	); err != nil {
		t.Fatal(err)
	}
	feDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(feDir, "app.js"), []byte("console.log('ok');\n//# sourceMappingURL=app.js.map\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dirtyFindings, err := Scan(Config{
		Target:          cleanApp,
		FrontendDir:     feDir,
		ExtraTerms:      []string{plantedIdentity},
		CheckHomePaths:  true,
		RequireTrimpath: true,
	})
	if err != nil {
		t.Fatalf("Scan(dirtyApp): %v", err)
	}
	if !hasSurfaceAndRule(dirtyFindings, "plist_and_text", "denylist_term_1") {
		t.Fatalf("expected plist_and_text denylist hit, got %+v", dirtyFindings)
	}
	if !hasSurfaceAndRule(dirtyFindings, "plist_and_text", "host_home_path") {
		t.Fatalf("expected plist_and_text host_home_path hit, got %+v", dirtyFindings)
	}
	if !hasSurfaceAndRule(dirtyFindings, "frontend_assets", "unexpected_sourcemap_reference") {
		t.Fatalf("expected frontend_assets sourcemap hit, got %+v", dirtyFindings)
	}
}

const (
	helperContents = "Contents/Helpers/AccessLayer Helpers.app/Contents/"
	plantedTerm    = "plantedterm"
)

// scanPlanted lays out an app bundle holding files[rel] = content and scans it
// with plantedTerm on the denylist.
func scanPlanted(t *testing.T, files map[string]string) []Finding {
	t.Helper()
	root := filepath.Join(t.TempDir(), "AccessLayer.app")
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	findings, err := Scan(Config{
		Target:         root,
		ExtraTerms:     []string{plantedTerm},
		CheckHomePaths: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	return findings
}

func reported(findings []Finding, rel, rule string) bool {
	for _, f := range findings {
		if f.File == rel && f.Rule == rule {
			return true
		}
	}
	return false
}

// TestThirdPartyRulesCoverNewLayout checks which bundle paths get the
// third-party rules. A third-party file still fails on a whole-word term, but
// not on a term inside a longer word. Every file the team builds fails on both.
func TestThirdPartyRulesCoverNewLayout(t *testing.T) {
	thirdParty := []string{
		helperContents + "MacOS/tor",
		helperContents + "MacOS/libevent-2.1.7.dylib",
		helperContents + "MacOS/anvil",
		helperContents + "MacOS/helios",
		"Contents/Resources/detector/python/bin/python3.12",
		"Contents/Resources/detector/python/lib/python3.12/site-packages/torch/lib/libtorch_cpu.dylib",
		"Contents/Resources/detector/model/tokenizer.json",
		"Contents/Resources/detector/model/sub/weights.bin",
		"Contents/Resources/licenses/tor/tor.txt",
		"Contents/Resources/licenses/python-packages/torch/LICENSE",
	}
	teamBuilt := []string{
		"Contents/MacOS/accesslayer",
		"Contents/Info.plist",
		helperContents + "MacOS/helperhost",
		helperContents + "Info.plist",
		helperContents + "MacOS/sub/tor",
		helperContents + "Resources/sandbox/tor.sb",
		"Contents/Resources/detector/server.py",
		"Contents/Resources/detector/policy.txt",
		"Contents/Resources/detector/model-manifest.json",
		"Contents/Resources/detector/pythonx/lib.py",
		"Contents/Resources/licenses/index.json",
		"Contents/Helpers/Other.app/Contents/MacOS/tor",
	}
	inWord := "xx" + plantedTerm + "yy\n"
	asWord := "xx " + plantedTerm + " yy\n"
	for _, rel := range thirdParty {
		if f := scanPlanted(t, map[string]string{rel: inWord}); reported(f, rel, "denylist_term_1") {
			t.Errorf("third-party %s: a term inside a word was reported", rel)
		}
		if f := scanPlanted(t, map[string]string{rel: asWord}); !reported(f, rel, "denylist_term_1") {
			t.Errorf("third-party %s: a whole-word term was not reported", rel)
		}
	}
	for _, rel := range teamBuilt {
		if f := scanPlanted(t, map[string]string{rel: inWord}); !reported(f, rel, "denylist_term_1") {
			t.Errorf("team-built %s: a term inside a word was not reported", rel)
		}
	}
}

// TestHelperHostBinaryScannedInFull checks that the helper host, which the
// team builds, gets the full scan while the pinned programs beside it get the
// third-party rules.
func TestHelperHostBinaryScannedInFull(t *testing.T) {
	host := helperContents + "MacOS/helperhost"
	anvil := helperContents + "MacOS/anvil"
	inWord := "xx" + plantedTerm + "yy\n"
	f := scanPlanted(t, map[string]string{host: inWord, anvil: inWord})
	if !reported(f, host, "denylist_term_1") {
		t.Errorf("a term in the helper host was not reported: %+v", f)
	}
	if reported(f, anvil, "denylist_term_1") {
		t.Errorf("a term inside a word in anvil was reported: %+v", f)
	}

	ci := "/Users/runner/work/foundry/src/lib.rs\n"
	f = scanPlanted(t, map[string]string{host: ci, anvil: ci})
	if !reported(f, host, "host_home_path") {
		t.Errorf("a CI home folder in the helper host was not reported: %+v", f)
	}
	if reported(f, anvil, "host_home_path") {
		t.Errorf("a CI home folder in anvil was reported: %+v", f)
	}

	other := "/Users/somebody/src/lib.rs\n"
	if f = scanPlanted(t, map[string]string{anvil: other}); !reported(f, anvil, "host_home_path") {
		t.Errorf("a home folder other than the CI one in anvil was not reported: %+v", f)
	}
}

const codeResources = "Contents/_CodeSignature/CodeResources"

// hashData is the base64 text of n bytes that holds plantedTerm, as a hash in
// a <data> element could by chance.
func hashData(t *testing.T, n int) string {
	t.Helper()
	text := "AA" + plantedTerm
	for len(text) < (n+2)/3*4 {
		text += "A"
	}
	if pad := n % 3; pad != 0 {
		text = text[:len(text)-(3-pad)] + strings.Repeat("=", 3-pad)
	}
	raw, err := base64.StdEncoding.DecodeString(text)
	if err != nil || len(raw) != n {
		t.Fatalf("hashData(%d): %d bytes, %v", n, len(raw), err)
	}
	return text
}

func codeResourcesWith(inner string) string {
	return "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n<plist version=\"1.0\"><dict><key>files2</key><dict>\n" +
		inner + "\n</dict></dict></plist>\n"
}

// TestCodeResourcesSkipsOnlyHashData checks that the app's CodeResources skips
// the text of a <data> element that holds a hash, and nothing else.
func TestCodeResourcesSkipsOnlyHashData(t *testing.T) {
	for _, n := range []int{20, 32} {
		hash := "<key>Resources/a.txt</key><dict><key>hash2</key><data>\n\t" + hashData(t, n) + "\n\t</data></dict>"
		if f := scanPlanted(t, map[string]string{codeResources: codeResourcesWith(hash)}); len(f) != 0 {
			t.Errorf("a %d-byte hash in <data> was reported: %+v", n, f)
		}
	}
	reportedCases := map[string]string{
		"a term in a key":                   "<key>Resources/" + plantedTerm + ".txt</key><dict></dict>",
		"a term in a string":                "<key>a</key><string>" + plantedTerm + "</string>",
		"a home folder in a string":         "<key>a</key><string>/Users/somebody/x</string>",
		"a 33-byte value in <data>":         "<key>a</key><data>" + hashData(t, 33) + "</data>",
		"a 16-byte value in <data>":         "<key>a</key><data>" + hashData(t, 16) + "</data>",
		"text that is not base64 in <data>": "<key>a</key><data>x " + plantedTerm + " x</data>",
	}
	for name, inner := range reportedCases {
		if f := scanPlanted(t, map[string]string{codeResources: codeResourcesWith(inner)}); len(f) == 0 {
			t.Errorf("%s: not reported", name)
		}
	}
	// Only the app's own CodeResources: the same hash elsewhere is still scanned.
	hash := "<key>a</key><data>" + hashData(t, 32) + "</data>"
	for _, rel := range []string{helperContents + "_CodeSignature/CodeResources", "Contents/Info.plist", "Contents/Resources/x.plist"} {
		if f := scanPlanted(t, map[string]string{rel: codeResourcesWith(hash)}); !reported(f, rel, "denylist_term_1") {
			t.Errorf("a hash in <data> of %s was not reported", rel)
		}
	}
}

const modelDir = "Contents/Resources/detector/model/"

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

// scanWith lays out an app bundle holding files and scans it with plantedTerm
// on the denylist, the model manifest manifest (name to SHA-256) and the
// exemption list exemptions, each written to a file when not empty.
func scanWith(t *testing.T, files map[string]string, manifest map[string]string, exemptions string) ([]Finding, error) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "AccessLayer.app")
	for rel, content := range files {
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cfg := Config{Target: root, ExtraTerms: []string{plantedTerm}, CheckHomePaths: true}
	if manifest != nil {
		raw, err := json.Marshal(map[string]any{"model": "m", "revision": "r", "files": manifest})
		if err != nil {
			t.Fatal(err)
		}
		cfg.ModelManifest = filepath.Join(t.TempDir(), "model-manifest.json")
		if err := os.WriteFile(cfg.ModelManifest, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if exemptions != "" {
		cfg.Exemptions = filepath.Join(t.TempDir(), "scan-exemptions.tsv")
		if err := os.WriteFile(cfg.Exemptions, []byte(exemptions), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return Scan(cfg)
}

// TestModelFileSkippedOnlyWhenHashMatches checks that the content of a model
// file is skipped only when its SHA-256 matches its manifest entry, and that
// its name is always scanned.
func TestModelFileSkippedOnlyWhenHashMatches(t *testing.T) {
	content := "{\"vocab\": \"" + plantedTerm + "\", \"path\": \"/home/somebody/x\"}\n"
	tok := modelDir + "tokenizer.json"
	if f, err := scanWith(t, map[string]string{tok: content}, map[string]string{"tokenizer.json": sha256Hex(content)}, ""); err != nil || len(f) != 0 {
		t.Fatalf("a model file that matches the manifest: %+v, %v", f, err)
	}
	cases := []struct {
		name     string
		files    map[string]string
		manifest map[string]string
		rel      string
		rule     string
	}{
		{"one changed byte", map[string]string{tok: content + " "}, map[string]string{"tokenizer.json": sha256Hex(content)}, tok, "denylist_term_1"},
		{"no manifest entry", map[string]string{tok: content}, map[string]string{"vocab.json": sha256Hex(content)}, tok, "host_home_path"},
		{"no manifest", map[string]string{tok: content}, nil, tok, "denylist_term_1"},
		{"a file in a subfolder", map[string]string{modelDir + "sub/tokenizer.json": content}, map[string]string{"tokenizer.json": sha256Hex(content)}, modelDir + "sub/tokenizer.json", "denylist_term_1"},
		{"the same file outside model/", map[string]string{"Contents/Resources/detector/tokenizer.json": content}, map[string]string{"tokenizer.json": sha256Hex(content)}, "Contents/Resources/detector/tokenizer.json", "denylist_term_1"},
		{"a term in the name", map[string]string{modelDir + plantedTerm + ".json": content}, map[string]string{plantedTerm + ".json": sha256Hex(content)}, modelDir + plantedTerm + ".json", "denylist_term_1"},
	}
	for _, c := range cases {
		f, err := scanWith(t, c.files, c.manifest, "")
		if err != nil || !reported(f, c.rel, c.rule) {
			t.Errorf("%s: %s not reported for %s: %+v, %v", c.name, c.rule, c.rel, f, err)
		}
	}
	if _, err := scanWith(t, map[string]string{tok: content}, map[string]string{"tokenizer.json": "not a hash"}, ""); err == nil {
		t.Error("a manifest entry that is not a SHA-256 was accepted")
	}
}

const pythonDir = "Contents/Resources/detector/python/"

func exemptionRow(rel, content string, kinds ...string) string {
	return rel + "\t" + sha256Hex(content) + "\t" + strings.Join(kinds, ",") + "\n"
}

// TestPythonExemptionsMatchPathHashAndKind checks that a finding in the
// detector's Python is skipped only when its path, the file's SHA-256 and the
// finding's kind all match a row, and that a row that skips nothing fails.
func TestPythonExemptionsMatchPathHashAndKind(t *testing.T) {
	file := pythonDir + "lib/python3.12/site-packages/pkg/example.py"
	other := pythonDir + "lib/python3.12/site-packages/pkg/other.py"
	content := "see /home/somebody/src\n"
	header := "# path\tsha256\tkinds\n"
	row := header + exemptionRow(file, content, "host_home_path")
	if f, err := scanWith(t, map[string]string{file: content}, nil, row); err != nil || len(f) != 0 {
		t.Fatalf("an exempt file: %+v, %v", f, err)
	}
	withTerm := "x " + plantedTerm + "\n" + content
	cases := []struct {
		name       string
		files      map[string]string
		exemptions string
		rel        string
		rule       string
	}{
		{"a denylist term in an exempt file", map[string]string{file: withTerm}, header + exemptionRow(file, withTerm, "host_home_path"), file, "denylist_term_1"},
		{"one changed byte", map[string]string{file: content + " "}, row, file, "host_home_path"},
		{"a changed file leaves its row unused", map[string]string{file: content + " "}, row, file, "unused_exemption"},
		{"a new file", map[string]string{file: content, other: content}, row, other, "host_home_path"},
		{"a row for a missing file", map[string]string{"Contents/Info.plist": "clean\n"}, row, file, "unused_exemption"},
		{"a row whose kinds skip nothing", map[string]string{file: "clean\n"}, header + exemptionRow(file, "clean\n", "host_home_path"), file, "unused_exemption"},
		{"a term in the file name", map[string]string{pythonDir + plantedTerm + ".txt": content}, header + exemptionRow(pythonDir+plantedTerm+".txt", content, "host_home_path"), pythonDir + plantedTerm + ".txt", "denylist_term_1"},
	}
	for _, c := range cases {
		f, err := scanWith(t, c.files, nil, c.exemptions)
		if err != nil || !reported(f, c.rel, c.rule) {
			t.Errorf("%s: %s not reported for %s: %+v, %v", c.name, c.rule, c.rel, f, err)
		}
	}
	refused := map[string]string{
		"a row outside detector/python/":   exemptionRow("Contents/Resources/detector/server.py", content, "host_home_path"),
		"a row for the model":              exemptionRow(modelDir+"vocab.json", content, "host_home_path"),
		"a path with ..":                   exemptionRow(pythonDir+"../server.py", content, "host_home_path"),
		"a kind upstream text cannot have": exemptionRow(file, content, "missing_trimpath"),
		"no kind":                          file + "\t" + sha256Hex(content) + "\t\n",
		"a short hash":                     file + "\tabc\thost_home_path\n",
		"two rows for one path":            exemptionRow(file, content, "host_home_path") + exemptionRow(file, content, "host_home_path"),
		"a row with four fields":           exemptionRow(file, content, "host_home_path")[:len(exemptionRow(file, content, "host_home_path"))-1] + "\tx\n",
	}
	for name, rows := range refused {
		if _, err := scanWith(t, map[string]string{file: content}, nil, header+rows); err == nil {
			t.Errorf("%s: the exemption list was accepted", name)
		}
	}
	// A row never names a denylist kind: the committed list would tie a term
	// of the uncommitted denylist to a file.
	for name, rows := range map[string]string{
		"a denylist kind":                    exemptionRow(file, withTerm, "denylist_term_1"),
		"a denylist kind beside a home path": exemptionRow(file, withTerm, "host_home_path", "denylist_term_1"),
		"a later denylist kind":              exemptionRow(file, withTerm, "denylist_term_12"),
	} {
		if _, err := scanWith(t, map[string]string{file: withTerm}, nil, header+rows); err == nil || !strings.Contains(err.Error(), "denylist") {
			t.Errorf("%s: the exemption list was not refused for its denylist kind: %v", name, err)
		}
	}
}

// TestEmitExemptionsListsOnlyPythonFindings checks that the generated list
// holds one row per Python file with a home folder finding, with its SHA-256,
// and that the list makes those findings pass and nothing else.
func TestEmitExemptionsListsOnlyPythonFindings(t *testing.T) {
	a := pythonDir + "lib/a.txt"
	b := pythonDir + "lib/b.txt"
	files := map[string]string{
		a:                     "x /home/somebody/y " + plantedTerm + "\n",
		b:                     "clean\n",
		"Contents/Info.plist": "<plist>" + plantedTerm + "</plist>\n",
	}
	f, err := scanWith(t, files, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	rows, err := exemptionRows(f, func(rel string) (string, error) {
		return sha256Hex(files[rel]), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	// The denylist finding in a gets no row, so it still fails the scan.
	want := exemptionRow(a, files[a], "host_home_path")
	if len(rows) != 1 || rows[0]+"\n" != want {
		t.Fatalf("rows = %q, want %q", rows, want)
	}
	f, err = scanWith(t, files, nil, "# generated\n"+strings.Join(rows, "\n")+"\n")
	if err != nil {
		t.Fatal(err)
	}
	if !reported(f, "Contents/Info.plist", "denylist_term_1") || !reported(f, a, "denylist_term_1") {
		t.Fatalf("with the generated list: %+v, want the Info.plist finding and the denylist finding in %s", f, a)
	}
	for _, x := range f {
		if x.Rule == "host_home_path" || (x.File != "Contents/Info.plist" && x.File != a) {
			t.Fatalf("with the generated list: %+v, want only the Info.plist finding and the denylist finding in %s", f, a)
		}
	}
}
