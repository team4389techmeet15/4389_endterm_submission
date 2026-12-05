// Command scan-bundle inspects packaged macOS .app bundles, Mach-O binaries,
// decompressed __zdebug_* DWARF sections, Go buildinfo (go version -m),
// plists, and frontend assets for anonymity or build-path leaks (DA-18).
//
// Matched denylist terms are NEVER printed to stdout or stderr; reports emit
// only the file path, inspected surface, and anonymous rule identifier.
//
// Prebuilt third-party files in the bundle (see thirdPartyPrefixes) get
// relaxed rules: a term counts only as a whole word, and the home folders of
// public CI builders are allowed. Every file the team builds gets the full scan.
//
// Three narrower rules skip upstream bytes that are pinned exactly (proposed
// decision DA-49 in docs/decisions.md): hash values in the app's CodeResources,
// model files whose SHA-256 matches the committed model manifest, and home
// folder findings in Python files listed with their SHA-256 in a committed
// exemption list. A changed file, a new file or a new finding kind still
// fails, and a denylist finding in the Python is never exempt.
package main

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"crypto/sha1"
	"crypto/sha256"
	"debug/buildinfo"
	"debug/dwarf"
	"debug/macho"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// Finding describes one anonymity or hygiene hit without leaking denylist text.
type Finding struct {
	File    string
	Surface string
	Rule    string
}

func (f Finding) String() string {
	return fmt.Sprintf("%s [%s]: %s", f.File, f.Surface, f.Rule)
}

// Config controls one bundle/binary anonymity scan.
type Config struct {
	Target          string
	FrontendDir     string
	DenylistFile    string
	RequireDenylist bool
	ExtraTerms      []string
	CheckHomePaths  bool
	RequireTrimpath bool
	// ModelManifest is the committed scripts/detector/model-manifest.json.
	// Empty skips no model file.
	ModelManifest string
	// Exemptions is the committed exemption list for the detector's Python.
	// Empty skips no finding.
	Exemptions string
}

type matcher struct {
	termsLower     []string // lowercased literal denylist/extra terms
	checkHomePaths bool
	// thirdParty selects the rules for prebuilt third-party files: a term
	// counts only as a whole word, and CI builder home folders are allowed.
	thirdParty bool
}

// helperMacOS holds the helper host, which the team builds, and the pinned
// service programs and libraries beside it (docs/design/configuration.md,
// section 5.1).
const helperMacOS = "Contents/Helpers/AccessLayer Helpers.app/Contents/MacOS/"

// thirdPartyPrefixes are the bundle folders that hold prebuilt third-party
// files, as paths relative to the app bundle. covers reports whether a path
// below the folder, given without the prefix, is third-party. Release builds
// of these programs embed their CI builder's home folder, and their text holds
// incidental substrings of short terms. Every other file, including the
// names of these files, gets the full scan.
var thirdPartyPrefixes = []struct {
	prefix string
	covers func(rest string) bool
}{
	// tor, its libraries, anvil and helios. Not the helper host, and nothing
	// in a subfolder.
	{helperMacOS, func(rest string) bool { return rest != "helperhost" && !strings.Contains(rest, "/") }},
	// The detector's Python runtime with its installed packages, and its model.
	{"Contents/Resources/detector/python/", func(string) bool { return true }},
	{"Contents/Resources/detector/model/", func(string) bool { return true }},
	// Upstream notices sit in one folder per component. The index beside
	// those folders is written by the build.
	{"Contents/Resources/licenses/", func(rest string) bool { return strings.Contains(rest, "/") }},
}

// ciHomePathSubstrings are the home folders of public CI builders (GitHub
// Actions on macOS and Linux). They identify no one and are allowed only in
// third-party files.
var ciHomePathSubstrings = []string{
	"/users/runner/",
	"/home/runner/",
}

// isThirdParty reports whether rel, a file path relative to the app bundle,
// is a prebuilt third-party file.
func isThirdParty(rel string) bool {
	for _, p := range thirdPartyPrefixes {
		if rest, ok := strings.CutPrefix(rel, p.prefix); ok && rest != "" && p.covers(rest) {
			return true
		}
	}
	return false
}

// forThirdParty is m with the third-party rules.
func (m *matcher) forThirdParty() *matcher {
	c := *m
	c.thirdParty = true
	return &c
}

// containsWord reports whether term occurs in low with no ASCII letter or
// digit directly before or after it.
func containsWord(low, term string) bool {
	isWordByte := func(b byte) bool {
		return b >= 'a' && b <= 'z' || b >= '0' && b <= '9'
	}
	for from := 0; ; {
		i := strings.Index(low[from:], term)
		if i < 0 {
			return false
		}
		start, end := from+i, from+i+len(term)
		if (start == 0 || !isWordByte(low[start-1])) && (end == len(low) || !isWordByte(low[end])) {
			return true
		}
		from = start + 1
	}
}

var homePathPatterns = []*regexp.Regexp{
	regexp.MustCompile(`(?i)/Users/[A-Za-z0-9._-]{2,}/`),
	regexp.MustCompile(`(?i)/home/[A-Za-z0-9._-]{2,}/`),
	regexp.MustCompile(`(?i)[A-Z]:\\Users\\[A-Za-z0-9._-]{2,}\\`),
}

// Known benign path prefixes that appear in Apple SDKs or standard docs (none are real user accounts).
var benignHomePathSubstrings = []string{
	"/users/shared/",
}

func newMatcher(terms []string, checkHomePaths bool) *matcher {
	seen := make(map[string]struct{}, len(terms))
	out := make([]string, 0, len(terms))
	for _, t := range terms {
		trimmed := strings.TrimSpace(t)
		if trimmed == "" {
			continue
		}
		low := strings.ToLower(trimmed)
		if _, ok := seen[low]; !ok {
			seen[low] = struct{}{}
			out = append(out, low)
		}
	}
	return &matcher{
		termsLower:     out,
		checkHomePaths: checkHomePaths,
	}
}

func (m *matcher) matchText(s string) []string {
	if s == "" {
		return nil
	}
	low := strings.ToLower(s)
	var rules []string
	for idx, term := range m.termsLower {
		if (!m.thirdParty && strings.Contains(low, term)) || (m.thirdParty && containsWord(low, term)) {
			rules = append(rules, fmt.Sprintf("denylist_term_%d", idx+1))
		}
	}
	if m.checkHomePaths {
		for _, pat := range homePathPatterns {
			locs := pat.FindAllStringIndex(s, -1)
			for _, loc := range locs {
				hit := strings.ToLower(s[loc[0]:loc[1]])
				benign := false
				for _, okSub := range benignHomePathSubstrings {
					if strings.Contains(hit, okSub) {
						benign = true
						break
					}
				}
				if m.thirdParty {
					for _, okSub := range ciHomePathSubstrings {
						if strings.Contains(hit, okSub) {
							benign = true
							break
						}
					}
				}
				if !benign {
					rules = append(rules, "host_home_path")
					break
				}
			}
		}
	}
	return rules
}

// LoadDenylist parses a line-oriented denylist file compatible with scripts/check-anonymity.sh.
func LoadDenylist(path string) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	var terms []string
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimRight(sc.Text(), " \t\r")
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		terms = append(terms, line)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	return terms, nil
}

// Scan inspects cfg.Target (and optional cfg.FrontendDir) and returns deduplicated findings.
func Scan(cfg Config) ([]Finding, error) {
	if strings.TrimSpace(cfg.Target) == "" {
		return nil, errors.New("scan-bundle: target path is required")
	}

	var terms []string
	if cfg.DenylistFile != "" {
		loaded, err := LoadDenylist(cfg.DenylistFile)
		if err != nil {
			if cfg.RequireDenylist || !errors.Is(err, os.ErrNotExist) {
				return nil, fmt.Errorf("scan-bundle: load denylist: %w", err)
			}
		} else {
			terms = append(terms, loaded...)
		}
	}
	if cfg.RequireDenylist && len(terms) == 0 {
		return nil, errors.New("scan-bundle: denylist is empty or missing")
	}
	terms = append(terms, cfg.ExtraTerms...)

	m := newMatcher(terms, cfg.CheckHomePaths)
	acc := &findingSet{seen: make(map[Finding]struct{})}
	up := &upstream{}
	if cfg.ModelManifest != "" {
		model, err := loadModelManifest(cfg.ModelManifest)
		if err != nil {
			return nil, err
		}
		up.model = model
	}
	if cfg.Exemptions != "" {
		exempt, err := loadExemptions(cfg.Exemptions)
		if err != nil {
			return nil, err
		}
		up.exempt = exempt
	}

	if err := scanPath(cfg.Target, cfg.Target, m, cfg.RequireTrimpath, up, acc); err != nil {
		return nil, err
	}
	up.reportUnused(acc)
	if cfg.FrontendDir != "" {
		if err := scanPath(cfg.FrontendDir, cfg.FrontendDir, m, false, nil, acc); err != nil {
			return nil, err
		}
	}

	return acc.sorted(), nil
}

const (
	// codeResourcesPath is the app's own seal. Its <data> elements hold the
	// SHA-1 and SHA-256 hashes of the sealed files, as base64.
	codeResourcesPath = "Contents/_CodeSignature/CodeResources"
	modelPrefix       = "Contents/Resources/detector/model/"
	pythonPrefix      = "Contents/Resources/detector/python/"
)

var (
	sha256Pattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
	plistDataElement = regexp.MustCompile(`<data>([^<]*)</data>`)
	// exemptKinds are the only finding kinds an exemption row can name. A
	// denylist kind never is: the committed list would tie a term of the
	// uncommitted denylist to a file.
	exemptKinds   = regexp.MustCompile(`^host_home_path$`)
	denylistKinds = regexp.MustCompile(`^denylist_term_`)
)

// maskHashData blanks the text of each <data> element that decodes to exactly
// a SHA-1 or a SHA-256 hash. With tens of thousands of sealed files, random
// base64 holds a short term by chance. Keys, strings and every other <data>
// element stay as they are.
func maskHashData(raw []byte) []byte {
	return plistDataElement.ReplaceAllFunc(raw, func(el []byte) []byte {
		text := bytes.Map(func(r rune) rune {
			if r == '\t' || r == '\n' || r == '\r' {
				return -1
			}
			return r
		}, el[len("<data>"):len(el)-len("</data>")])
		dec, err := base64.StdEncoding.DecodeString(string(text))
		if err != nil || (len(dec) != sha1.Size && len(dec) != sha256.Size) {
			return el
		}
		return []byte("<data></data>")
	})
}

// exemption is one row of the exemption list: a Python file pinned by its
// SHA-256, and the finding kinds the scan skips in its content. used records
// each kind that skipped a finding.
type exemption struct {
	sha   string
	kinds map[string]bool
	used  map[string]bool
}

// upstream holds the rules for pinned upstream files in the bundle.
type upstream struct {
	// model maps each model file name to its SHA-256.
	model map[string]string
	// exempt maps a path relative to the bundle to its exemption.
	exempt map[string]*exemption
}

func loadModelManifest(file string) (map[string]string, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("scan-bundle: model manifest: %w", err)
	}
	var mf struct {
		Files map[string]string `json:"files"`
	}
	if err := json.Unmarshal(raw, &mf); err != nil || len(mf.Files) == 0 {
		return nil, fmt.Errorf("scan-bundle: model manifest %s lists no files", file)
	}
	for name, sum := range mf.Files {
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\\") || !sha256Pattern.MatchString(sum) {
			return nil, fmt.Errorf("scan-bundle: model manifest %s: bad entry for %q", file, name)
		}
	}
	return mf.Files, nil
}

// loadExemptions reads the exemption list: lines of "<path>\t<sha256>\t<kinds>",
// where kinds is a comma-separated list. Blank lines and lines that start
// with # are comments. Every path must be a file under the detector's
// Python, and every kind one of exemptKinds.
func loadExemptions(file string) (map[string]*exemption, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return nil, fmt.Errorf("scan-bundle: exemption list: %w", err)
	}
	out := make(map[string]*exemption)
	for i, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "#") {
			continue
		}
		bad := func(why string) error {
			return fmt.Errorf("scan-bundle: exemption list %s line %d: %s", file, i+1, why)
		}
		fields := strings.Split(line, "\t")
		if len(fields) != 3 {
			return nil, bad("want a path, a SHA-256 and the kinds, separated by tabs")
		}
		rel, sum, kinds := fields[0], fields[1], fields[2]
		rest, ok := strings.CutPrefix(rel, pythonPrefix)
		if !ok || rest == "" || path.Clean(rel) != rel || strings.Contains("/"+rel+"/", "/../") {
			return nil, bad("the path is not a file under " + pythonPrefix)
		}
		if !sha256Pattern.MatchString(sum) {
			return nil, bad("the SHA-256 is not 64 lowercase hex digits")
		}
		if _, dup := out[rel]; dup {
			return nil, bad("a second row for the same path")
		}
		ex := &exemption{sha: sum, kinds: make(map[string]bool), used: make(map[string]bool)}
		for _, k := range strings.Split(kinds, ",") {
			if denylistKinds.MatchString(k) {
				return nil, bad("a row names a denylist kind, and a denylist finding is never exempt")
			}
			if !exemptKinds.MatchString(k) || ex.kinds[k] {
				return nil, bad("a kind is empty, repeated, or not host_home_path")
			}
			ex.kinds[k] = true
		}
		out[rel] = ex
	}
	return out, nil
}

func fileSHA256(file string) (string, error) {
	f, err := os.Open(file)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// scan scans the third-party file at path under the rules for pinned
// upstream files. It reports whether it handled the file. A model file whose
// SHA-256 matches the manifest is not scanned. A Python file whose path and
// SHA-256 match a row is scanned, and only the findings of the row's kinds
// are dropped.
func (u *upstream) scan(file, rel string, m *matcher, requireTrimpath bool, acc *findingSet) (bool, error) {
	if u == nil {
		return false, nil
	}
	if name, ok := strings.CutPrefix(rel, modelPrefix); ok {
		want, listed := u.model[name]
		if !listed {
			return false, nil
		}
		got, err := fileSHA256(file)
		if err != nil {
			return false, fmt.Errorf("scan-bundle: hash %s: %w", rel, err)
		}
		return got == want, nil
	}
	ex, ok := u.exempt[rel]
	if !ok {
		return false, nil
	}
	got, err := fileSHA256(file)
	if err != nil {
		return false, fmt.Errorf("scan-bundle: hash %s: %w", rel, err)
	}
	if got != ex.sha {
		return false, nil
	}
	own := &findingSet{seen: make(map[Finding]struct{})}
	if err := scanFile(file, rel, m, requireTrimpath, own); err != nil {
		return false, err
	}
	for _, f := range own.list {
		if ex.kinds[f.Rule] {
			ex.used[f.Rule] = true
			continue
		}
		acc.addOne(f.File, f.Surface, f.Rule)
	}
	return true, nil
}

// reportUnused adds a finding for each row kind that skipped nothing, so the
// list holds no row for a file that changed or left the bundle.
func (u *upstream) reportUnused(acc *findingSet) {
	if u == nil {
		return
	}
	for rel, ex := range u.exempt {
		for k := range ex.kinds {
			if !ex.used[k] {
				acc.addOne(rel, "scan_exemptions", "unused_exemption")
			}
		}
	}
}

// exemptionRows lists one exemption row for each Python file with findings
// that a row can skip, with sum(rel) as its SHA-256 and its kinds sorted.
// Findings in file names and of other kinds, denylist kinds among them, get no
// row, so they still fail the scan.
func exemptionRows(findings []Finding, sum func(rel string) (string, error)) ([]string, error) {
	kinds := make(map[string]map[string]bool)
	for _, f := range findings {
		if !strings.HasPrefix(f.File, pythonPrefix) || f.Surface == "file_path" || f.Surface == "symlink_target" ||
			f.Surface == "scan_exemptions" || !exemptKinds.MatchString(f.Rule) {
			continue
		}
		if kinds[f.File] == nil {
			kinds[f.File] = make(map[string]bool)
		}
		kinds[f.File][f.Rule] = true
	}
	var rows []string
	for rel, set := range kinds {
		h, err := sum(rel)
		if err != nil {
			return nil, err
		}
		var list []string
		for k := range set {
			list = append(list, k)
		}
		sort.Strings(list)
		rows = append(rows, rel+"\t"+h+"\t"+strings.Join(list, ","))
	}
	sort.Strings(rows)
	return rows, nil
}

type findingSet struct {
	seen map[Finding]struct{}
	list []Finding
}

func (fs *findingSet) add(file, surface string, rules []string) {
	for _, r := range rules {
		f := Finding{File: file, Surface: surface, Rule: r}
		if _, ok := fs.seen[f]; !ok {
			fs.seen[f] = struct{}{}
			fs.list = append(fs.list, f)
		}
	}
}

func (fs *findingSet) addOne(file, surface, rule string) {
	fs.add(file, surface, []string{rule})
}

func (fs *findingSet) sorted() []Finding {
	out := append([]Finding(nil), fs.list...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].File != out[j].File {
			return out[i].File < out[j].File
		}
		if out[i].Surface != out[j].Surface {
			return out[i].Surface < out[j].Surface
		}
		return out[i].Rule < out[j].Rule
	})
	return out
}

func scanPath(root, target string, m *matcher, requireTrimpath bool, up *upstream, acc *findingSet) error {
	info, err := os.Lstat(target)
	if err != nil {
		return fmt.Errorf("scan-bundle: stat %s: %w", target, err)
	}
	if !info.IsDir() {
		rel := filepath.Base(target)
		return scanFile(target, rel, m, requireTrimpath, acc)
	}
	return filepath.WalkDir(target, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			rel = path
		}
		rel = filepath.ToSlash(rel)
		if rel != "." {
			acc.add(rel, "file_path", m.matchText(rel))
		}
		if d.IsDir() {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			if linkTarget, lErr := os.Readlink(path); lErr == nil {
				acc.add(rel, "symlink_target", m.matchText(linkTarget))
			}
			return nil
		}
		if isThirdParty(rel) {
			if done, err := up.scan(path, rel, m.forThirdParty(), requireTrimpath, acc); done || err != nil {
				return err
			}
			return scanFile(path, rel, m.forThirdParty(), requireTrimpath, acc)
		}
		return scanFile(path, rel, m, requireTrimpath, acc)
	})
}

func scanFile(path, rel string, m *matcher, requireTrimpath bool, acc *findingSet) error {
	// 1. Inspect Mach-O slices (single-arch or Fat/Universal) if this is a Mach-O binary.
	isMachO := scanMachO(path, rel, m, acc)

	// 2. Inspect Go buildinfo (equivalent to `go version -m`) if this is a Go binary.
	if bi, err := buildinfo.ReadFile(path); err == nil && bi != nil {
		scanBuildInfo(rel, bi, m, requireTrimpath, acc)
	}

	// 3. Read raw bytes for printable ASCII & UTF-16LE string scanning (`strings -a`) and text/plist checks.
	raw, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("scan-bundle: read %s: %w", rel, err)
	}
	if rel == codeResourcesPath {
		raw = maskHashData(raw)
	}
	scanPrintableStrings(rel, raw, m, acc)
	scanUTF16LEStrings(rel, raw, m, acc)

	if !isMachO {
		ext := strings.ToLower(filepath.Ext(rel))
		switch ext {
		case ".plist", ".xml", ".entitlements", ".json", ".js", ".mjs", ".css", ".html", ".svg", ".txt":
			acc.add(rel, "plist_and_text", m.matchText(string(raw)))
		}
		if ext == ".js" || ext == ".mjs" || ext == ".css" {
			if bytes.Contains(raw, []byte("sourceMappingURL=")) {
				acc.addOne(rel, "frontend_assets", "unexpected_sourcemap_reference")
			}
		}
	}
	return nil
}

func scanMachO(path, rel string, m *matcher, acc *findingSet) bool {
	if fat, err := macho.OpenFat(path); err == nil {
		defer fat.Close()
		for _, arch := range fat.Arches {
			scanMachOSlice(rel, arch.File, m, acc)
		}
		return true
	}
	f, err := macho.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	scanMachOSlice(rel, f, m, acc)
	return true
}

func scanMachOSlice(rel string, f *macho.File, m *matcher, acc *findingSet) {
	// Load commands (LC_RPATH, LC_ID_DYLIB, LC_LOAD_DYLIB, raw command bytes).
	for _, load := range f.Loads {
		switch lc := load.(type) {
		case *macho.Rpath:
			acc.add(rel, "macho_load_commands", m.matchText(lc.Path))
		case *macho.Dylib:
			acc.add(rel, "macho_load_commands", m.matchText(lc.Name))
		}
		for _, s := range extractASCIIPrintable(load.Raw(), 4) {
			acc.add(rel, "macho_load_commands", m.matchText(s))
		}
	}

	// Symbol table names.
	if f.Symtab != nil {
		for _, sym := range f.Symtab.Syms {
			acc.add(rel, "macho_symtab", m.matchText(sym.Name))
		}
	}

	// Decompressed DWARF via debug/macho + debug/dwarf (auto-decompresses __zdebug_*).
	if d, err := f.DWARF(); err == nil && d != nil {
		scanDWARFData(rel, d, m, acc)
	}

	// Directly scan raw/zlib-decompressed __debug_* and __zdebug_* sections so even
	// unreferenced DWARF string-table entries are covered.
	for _, sec := range f.Sections {
		if !strings.HasPrefix(sec.Name, "__debug_") && !strings.HasPrefix(sec.Name, "__zdebug_") {
			continue
		}
		data, err := sec.Data()
		if err != nil || len(data) == 0 {
			continue
		}
		if strings.HasPrefix(sec.Name, "__zdebug_") {
			if decomp, ok := decompressZDebug(data); ok {
				data = decomp
			}
		}
		for _, s := range extractASCIIPrintable(data, 4) {
			acc.add(rel, "macho_dwarf", m.matchText(s))
		}
	}
}

func scanDWARFData(rel string, d *dwarf.Data, m *matcher, acc *findingSet) {
	r := d.Reader()
	for {
		entry, err := r.Next()
		if err != nil || entry == nil {
			break
		}
		for _, field := range entry.Field {
			if s, ok := field.Val.(string); ok {
				acc.add(rel, "macho_dwarf", m.matchText(s))
			}
		}
		if entry.Tag == dwarf.TagCompileUnit {
			lr, err := d.LineReader(entry)
			if err == nil && lr != nil {
				for _, lf := range lr.Files() {
					if lf != nil {
						acc.add(rel, "macho_dwarf", m.matchText(lf.Name))
					}
				}
			}
		}
	}
}

// decompressZDebug decodes GNU ZLIB-compressed __zdebug_* sections ("ZLIB" + 8-byte BE size + zlib stream).
func decompressZDebug(data []byte) ([]byte, bool) {
	if len(data) < 12 || string(data[:4]) != "ZLIB" {
		return nil, false
	}
	expected := binary.BigEndian.Uint64(data[4:12])
	// Cap allocation to guard against malformed huge headers.
	if expected > 256*1024*1024 {
		return nil, false
	}
	zr, err := zlib.NewReader(bytes.NewReader(data[12:]))
	if err != nil {
		return nil, false
	}
	defer zr.Close()
	out, err := io.ReadAll(io.LimitReader(zr, int64(expected)+1))
	if err != nil {
		return nil, false
	}
	return out, true
}

func scanBuildInfo(rel string, bi *buildinfo.BuildInfo, m *matcher, requireTrimpath bool, acc *findingSet) {
	acc.add(rel, "go_buildinfo", m.matchText(bi.GoVersion))
	acc.add(rel, "go_buildinfo", m.matchText(bi.Path))
	acc.add(rel, "go_buildinfo", m.matchText(bi.Main.Path))
	acc.add(rel, "go_buildinfo", m.matchText(bi.Main.Version))
	for _, dep := range bi.Deps {
		acc.add(rel, "go_buildinfo", m.matchText(dep.Path))
		acc.add(rel, "go_buildinfo", m.matchText(dep.Version))
		if dep.Replace != nil {
			acc.add(rel, "go_buildinfo", m.matchText(dep.Replace.Path))
		}
	}
	hasTrimpath := false
	for _, s := range bi.Settings {
		acc.add(rel, "go_buildinfo", m.matchText(s.Key+"="+s.Value))
		if s.Key == "-trimpath" && s.Value == "true" {
			hasTrimpath = true
		}
		if strings.HasPrefix(s.Key, "vcs.") {
			acc.addOne(rel, "go_buildinfo", "unexpected_vcs_metadata_"+s.Key)
		}
	}
	if requireTrimpath && !hasTrimpath {
		acc.addOne(rel, "go_buildinfo", "missing_trimpath")
	}
}

func scanPrintableStrings(rel string, data []byte, m *matcher, acc *findingSet) {
	for _, s := range extractASCIIPrintable(data, 4) {
		acc.add(rel, "raw_strings", m.matchText(s))
	}
}

func scanUTF16LEStrings(rel string, data []byte, m *matcher, acc *findingSet) {
	// Scan both even (offset=0) and odd (offset=1) byte alignments, plus both
	// UTF-16LE and UTF-16BE (used by Apple binary plists for non-ASCII strings).
	for _, offset := range []int{0, 1} {
		var curLE, curBE []byte
		flushLE := func() {
			if len(curLE) >= 4 {
				acc.add(rel, "raw_strings_utf16", m.matchText(string(curLE)))
			}
			curLE = curLE[:0]
		}
		flushBE := func() {
			if len(curBE) >= 4 {
				acc.add(rel, "raw_strings_utf16", m.matchText(string(curBE)))
			}
			curBE = curBE[:0]
		}
		for i := offset; i+1 < len(data); i += 2 {
			b0, b1 := data[i], data[i+1]
			if b1 == 0 && b0 >= 0x20 && b0 <= 0x7e {
				curLE = append(curLE, b0)
			} else {
				flushLE()
			}
			if b0 == 0 && b1 >= 0x20 && b1 <= 0x7e {
				curBE = append(curBE, b1)
			} else {
				flushBE()
			}
		}
		flushLE()
		flushBE()
	}
}

func extractASCIIPrintable(data []byte, minLen int) []string {
	var out []string
	start := -1
	for i, b := range data {
		if b >= 0x20 && b <= 0x7e {
			if start < 0 {
				start = i
			}
		} else if start >= 0 {
			if i-start >= minLen {
				out = append(out, string(data[start:i]))
			}
			start = -1
		}
	}
	if start >= 0 && len(data)-start >= minLen {
		out = append(out, string(data[start:]))
	}
	return out
}

// emitExemptions prints the exemption rows for findings to stdout and returns
// the findings that those rows do not skip, from a second scan with them.
func emitExemptions(cfg Config, findings []Finding) ([]Finding, error) {
	rows, err := exemptionRows(findings, func(rel string) (string, error) {
		return fileSHA256(filepath.Join(cfg.Target, filepath.FromSlash(rel)))
	})
	if err != nil {
		return nil, err
	}
	tmp, err := os.CreateTemp("", "scan-exemptions-*.tsv")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(strings.Join(rows, "\n") + "\n")
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return nil, err
	}
	cfg.Exemptions = tmp.Name()
	rest, err := Scan(cfg)
	if err != nil {
		return nil, err
	}
	for _, r := range rows {
		fmt.Println(r)
	}
	return rest, nil
}

type multiFlag []string

func (m *multiFlag) String() string { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func main() {
	var (
		target          = flag.String("target", "", "path to packaged .app bundle, directory, or Mach-O binary")
		frontendDir     = flag.String("frontend-dir", "", "optional built frontend assets directory to scan alongside target")
		denylistFile    = flag.String("denylist", "", "path to anonymity denylist file")
		requireDenylist = flag.Bool("require-denylist", false, "fail if denylist file is missing or empty")
		checkHomePaths  = flag.Bool("check-home-paths", true, "flag leaked /Users/<name>/, /home/<name>/, or C:\\Users\\<name>\\ paths")
		requireTrimpath = flag.Bool("require-trimpath", true, "require -trimpath=true and no vcs.* metadata on Go binaries")
		modelManifest   = flag.String("model-manifest", "", "committed model manifest: the content of a model file whose SHA-256 matches its entry is not scanned")
		exemptions      = flag.String("exemptions", "", "committed exemption list for the detector's Python (path, SHA-256 and finding kinds)")
		emit            = flag.Bool("emit-exemptions", false, "print an exemption row for each Python file with home folder findings, and fail only on the other findings")
		extras          multiFlag
	)
	flag.Var(&extras, "extra", "additional literal term to scan for (repeatable; intended for self-tests)")
	flag.Parse()

	cfg := Config{
		Target:          *target,
		FrontendDir:     *frontendDir,
		DenylistFile:    *denylistFile,
		RequireDenylist: *requireDenylist,
		ExtraTerms:      extras,
		CheckHomePaths:  *checkHomePaths,
		RequireTrimpath: *requireTrimpath,
		ModelManifest:   *modelManifest,
		Exemptions:      *exemptions,
	}
	findings, err := Scan(cfg)
	if err == nil && *emit {
		findings, err = emitExemptions(cfg, findings)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "scan-bundle error: %v\n", err)
		os.Exit(2)
	}
	if len(findings) > 0 {
		fmt.Fprintf(os.Stderr, "scan-bundle FAILED (%d findings; matched terms suppressed):\n", len(findings))
		for _, f := range findings {
			fmt.Fprintf(os.Stderr, "  - %s\n", f.String())
		}
		os.Exit(1)
	}
	if *emit {
		// Standard output holds only the rows.
		fmt.Fprintf(os.Stderr, "scan-bundle: every other finding is clear (%s)\n", *target)
		return
	}
	fmt.Printf("scan-bundle PASSED (%s): zero anonymity or build-path findings\n", *target)
}
