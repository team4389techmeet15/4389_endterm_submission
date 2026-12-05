package main

import (
	"fmt"
	"net/url"
	"os"
	"path"
	"regexp"
	"strings"
	"testing"
)

// binariesLockRequired names the rows that the build and the license notices read.
var binariesLockRequired = []string{
	"tor", "tor-sums", "tor-sums-asc",
	"foundry", "foundry-sha256", "foundry-license-mit", "foundry-license-apache",
	"helios", "helios-license",
	"python", "python-sums",
	"tor-license-gpl3", "tokenizers-license",
	"python-lib-openssl", "python-lib-bzip2", "python-lib-expat", "python-lib-mpdecimal",
	"python-lib-liblzma", "python-lib-libffi", "python-lib-libuuid",
	"cpython-license-rst", "cpython-hacl-license",
}

var (
	lockNameRE   = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	lockSHA256RE = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// checkBinariesLock returns one error for each rule of helpers/binaries.lock that text breaks.
func checkBinariesLock(text string, required []string) []error {
	var errs []error
	bad := func(n int, format string, args ...any) {
		errs = append(errs, fmt.Errorf("line %d: "+format, append([]any{n}, args...)...))
	}
	seen := map[string]bool{}
	for i, line := range strings.Split(text, "\n") {
		n := i + 1
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 5 {
			bad(n, "%d tab-separated fields, want 5", len(f))
			continue
		}
		name, version, rawURL, sum, license := f[0], f[1], f[2], f[3], f[4]
		blank := false
		for _, v := range f {
			if v == "" || strings.ContainsAny(v, " \r\v\f") {
				blank = true
			}
		}
		if blank {
			bad(n, "empty field or field with spaces")
			continue
		}
		if !lockNameRE.MatchString(name) {
			bad(n, "name %q is not lowercase words joined by '-'", name)
		}
		if seen[name] {
			bad(n, "duplicate name %q", name)
		}
		seen[name] = true
		u, err := url.Parse(rawURL)
		switch {
		case err != nil:
			bad(n, "url: %v", err)
		case u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "":
			bad(n, "url %q is not a plain https URL", rawURL)
		case strings.HasSuffix(u.Path, "/") || path.Base(u.Path) == "/":
			bad(n, "url %q names no file", rawURL)
		case !strings.Contains(u.Path, version):
			bad(n, "url %q does not contain version %q", rawURL, version)
		}
		if !lockSHA256RE.MatchString(sum) {
			bad(n, "sha256 %q is not 64 lowercase hex digits", sum)
		}
		if license != "-" && (path.IsAbs(license) || path.Clean(license) != license || license == ".." || strings.HasPrefix(license, "../")) {
			bad(n, "license %q is not \"-\" or a clean relative path", license)
		}
	}
	for _, name := range required {
		if !seen[name] {
			errs = append(errs, fmt.Errorf("missing row %q", name))
		}
	}
	return errs
}

func TestBinariesLockWellFormed(t *testing.T) {
	data, err := os.ReadFile("helpers/binaries.lock")
	if err != nil {
		t.Fatal(err)
	}
	for _, err := range checkBinariesLock(string(data), binariesLockRequired) {
		t.Error(err)
	}
}

func TestBinariesLockCheckRefusesBadRows(t *testing.T) {
	const sum = "0afc78ae11288edd5e5cbb6f3ca45ede0505f275aabd95ccccd620630ee59e28"
	good := "# comment\nx\t1.0\thttps://example.org/1.0/x.tar.gz\t" + sum + "\tx/LICENSE\n"
	if errs := checkBinariesLock(good, []string{"x"}); len(errs) != 0 {
		t.Fatalf("good lock refused: %v", errs)
	}
	for _, tc := range []struct{ name, text, want string }{
		{"four fields", "x\t1.0\thttps://example.org/1.0/x\t" + sum + "\n", "tab-separated fields, want 5"},
		{"empty field", "x\t\thttps://example.org/1.0/x\t" + sum + "\t-\n", "empty field"},
		{"space in field", "x\t1.0\thttps://example.org/1.0/x\t" + sum + "\t- \n", "spaces"},
		{"uppercase sha", "x\t1.0\thttps://example.org/1.0/x\t" + strings.ToUpper(sum) + "\t-\n", "64 lowercase hex"},
		{"short sha", "x\t1.0\thttps://example.org/1.0/x\t" + sum[1:] + "\t-\n", "64 lowercase hex"},
		{"http url", "x\t1.0\thttp://example.org/1.0/x\t" + sum + "\t-\n", "plain https"},
		{"url with query", "x\t1.0\thttps://example.org/1.0/x?a=b\t" + sum + "\t-\n", "plain https"},
		{"wrong version", "x\t1.1\thttps://example.org/1.0/x\t" + sum + "\t-\n", "does not contain version"},
		{"directory url", "x\t1.0\thttps://example.org/1.0/\t" + sum + "\t-\n", "names no file"},
		{"duplicate name", "x\t1.0\thttps://example.org/1.0/x\t" + sum + "\t-\nx\t1.0\thttps://example.org/1.0/y\t" + sum + "\t-\n", "duplicate name"},
		{"bad name", "X_1\t1.0\thttps://example.org/1.0/x\t" + sum + "\t-\n", "lowercase words"},
		{"absolute license", "x\t1.0\thttps://example.org/1.0/x\t" + sum + "\t/etc/LICENSE\n", "clean relative path"},
		{"parent license", "x\t1.0\thttps://example.org/1.0/x\t" + sum + "\t../LICENSE\n", "clean relative path"},
		{"missing required row", "y\t1.0\thttps://example.org/1.0/y\t" + sum + "\t-\n", `missing row "x"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := checkBinariesLock(tc.text, []string{"x"})
			for _, err := range errs {
				if strings.Contains(err.Error(), tc.want) {
					return
				}
			}
			t.Errorf("no error containing %q; got %v", tc.want, errs)
		})
	}
}

// TestNPMLicensesNameLockRows checks helpers/npm-licenses.tsv: each row names one package
// once, and each notice is a row of binaries.lock or a file name in the package folder.
func TestNPMLicensesNameLockRows(t *testing.T) {
	lock, err := os.ReadFile("helpers/binaries.lock")
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]bool{}
	for _, line := range strings.Split(string(lock), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			rows[strings.SplitN(line, "\t", 2)[0]] = true
		}
	}
	data, err := os.ReadFile("helpers/npm-licenses.tsv")
	if err != nil {
		t.Fatal(err)
	}
	spec := regexp.MustCompile(`^(@[a-z0-9._-]+/)?[a-z0-9._-]+@[0-9]+\.[0-9]+\.[0-9]+$`)
	file := regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	seen, used := map[string]bool{}, map[string]bool{}
	for i, line := range strings.Split(string(data), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Split(line, "\t")
		if len(f) != 2 || !spec.MatchString(f[0]) {
			t.Errorf("line %d: want package@version, a tab and a notice: %q", i+1, line)
			continue
		}
		if seen[f[0]] {
			t.Errorf("line %d: %s named twice", i+1, f[0])
		}
		seen[f[0]] = true
		switch kind, name, _ := strings.Cut(f[1], ":"); {
		case kind == "lock" && rows[name]:
			used[name] = true
		case kind == "package" && file.MatchString(name) && name != "." && name != "..":
		default:
			t.Errorf("line %d: notice %q is not lock:<row of binaries.lock> or package:<file name>", i+1, f[1])
		}
	}
	for row := range rows {
		if strings.HasPrefix(row, "npm-license-") && !used[row] {
			t.Errorf("binaries.lock row %s is named by no package in npm-licenses.tsv", row)
		}
	}
}
