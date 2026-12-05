package archtest

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	root := filepath.Clean(filepath.Join(wd, "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("could not locate go.mod from %s: %v", wd, err)
	}
	return root
}

type buildTagSet struct {
	name  string
	flags []string
	env   []string
}

func TestRepositoryArchitectureInvariants(t *testing.T) {
	root := repoRoot(t)
	for _, tc := range repoBuildTagSets {
		t.Run(tc.name, func(t *testing.T) {
			violations, err := Check(Options{
				Dir:        root,
				ModulePath: "accesslayer",
				BuildFlags: tc.flags,
				Env:        tc.env,
			})
			if err != nil {
				t.Fatalf("archtest.Check(%s) failed: %v", tc.name, err)
			}
			if len(violations) > 0 {
				var lines []string
				for _, v := range violations {
					lines = append(lines, v.String())
				}
				t.Fatalf("architecture invariant violations (%s):\n%s", tc.name, strings.Join(lines, "\n"))
			}
		})
	}
}

func writeFixtureModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if _, hasGoMod := files["go.mod"]; !hasGoMod {
		files["go.mod"] = "module accesslayer\n\ngo 1.26.11\n"
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("MkdirAll(%s): %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
			t.Fatalf("WriteFile(%s): %v", rel, err)
		}
	}
	return dir
}

func assertHasRule(t *testing.T, violations []Violation, wantRule, wantSubstr string) {
	t.Helper()
	for _, v := range violations {
		if v.Rule == wantRule && (wantSubstr == "" || strings.Contains(v.Detail, wantSubstr) || strings.Contains(v.Package, wantSubstr)) {
			return
		}
	}
	t.Fatalf("expected violation rule=%q substr=%q, got %v", wantRule, wantSubstr, violations)
}

func assertRuleAt(t *testing.T, violations []Violation, wantRule string, positions ...string) {
	t.Helper()
	for _, pos := range positions {
		if !slices.ContainsFunc(violations, func(v Violation) bool { return v.Rule == wantRule && v.Position == pos }) {
			t.Errorf("expected violation rule=%q at %s, got %v", wantRule, pos, violations)
		}
	}
}

func assertNoViolations(t *testing.T, violations []Violation) {
	t.Helper()
	if len(violations) > 0 {
		t.Fatalf("expected no violations, got %v", violations)
	}
}

func checkFixture(t *testing.T, files map[string]string) []Violation {
	t.Helper()
	vs, err := Check(Options{Dir: writeFixtureModule(t, files), ModulePath: "accesslayer"})
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	return vs
}

// The packages that see model output or external content must not reach the signing session
// or the grants that spend for the user (TOB-37; audit/01-eligibility-gate.md 4.1).
func TestPlantedSessionAndGrantImportsAreCaught(t *testing.T) {
	for _, from := range []string{"internal/turn", "internal/model/openai", "internal/web", "internal/watch"} {
		for _, to := range []string{"internal/session", "internal/grants"} {
			t.Run(from+"->"+to, func(t *testing.T) {
				target, user := filepath.Base(to), filepath.Base(from)
				dir := writeFixtureModule(t, map[string]string{
					to + "/x.go":   "package " + target + "\nvar X = 1\n",
					from + "/u.go": "package " + user + "\nimport \"accesslayer/" + to + "\"\nvar _ = " + target + ".X\n",
				})
				vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
				if err != nil {
					t.Fatalf("Check: %v", err)
				}
				assertHasRule(t, vs, "package-dag", to)
			})
		}
	}
}

// golang.org/x/sys/unix must mirror every raw socket/syscall/exec ban in syscall, and
// native C/ObjC/Swift files must not bypass Go egress or exec rules (TOB-37).
func TestUnixSyscallMirrorsAndNativeSourceChecks(t *testing.T) {
	unixBans := forbiddenExecSyms["golang.org/x/sys/unix"]
	for sym := range forbiddenExecSyms["syscall"] {
		if !unixBans[sym] {
			t.Errorf("forbiddenExecSyms[golang.org/x/sys/unix] missing syscall ban %q", sym)
		}
	}
	for name, tc := range map[string]struct {
		file, body, want string
	}{
		"objc_nsurlsession": {"cmd/desktop/bad.m", "void f(void) { [NSURLSession sharedSession]; }\n", "NSURLSession"},
		"objc_nstask":       {"cmd/desktop/bad.m", "void f(void) { [NSTask new]; }\n", "NSTask"},
		"c_inet_socket":     {"cmd/desktop/helperhost_darwin.m", "int f(void) { return socket(AF_INET, 1, 0); }\n", "AF_INET"},
		"c_unlisted_socket": {"internal/secrets/bad.c", "int f(void) { return socket(1, 1, 0); }\n", "socket"},
		"c_system_call":     {"internal/secrets/bad.c", "int f(void) { return system(\"id\"); }\n", "system"},
		"swift_urlsession":  {"cmd/desktop/bad.swift", "let _ = URLSession.shared\n", "URLSession"},
		// VHA-027: every other native route to the network, a process or run-time code.
		"c_pf_inet":             {"cmd/desktop/helperhost_darwin.m", "int f(void) { return socket(PF_INET6, 1, 0); }\n", "PF_INET6"},
		"objc_nwconnection":     {"cmd/desktop/bad.m", "void f(void) { nw_connection_t c = nw_connection_create(e, p); }\n", "nw_connection_create"},
		"swift_nwconnection":    {"cmd/desktop/bad.swift", "let c = NWConnection(host: \"x\", port: 443, using: .tls)\n", "NWConnection"},
		"swift_nwlistener":      {"cmd/desktop/bad.swift", "let l = try NWListener(using: .tcp)\n", "NWListener"},
		"c_cfstream":            {"cmd/desktop/bad.m", "void f(void) { CFStreamCreatePairWithSocketToHost(NULL, h, 443, &r, &w); }\n", "CFStreamCreatePairWithSocketToHost"},
		"c_cfsocket":            {"internal/secrets/bad.c", "void f(void) { CFSocketCreate(NULL, 2, 1, 6, 0, NULL, NULL); }\n", "CFSocketCreate"},
		"objc_nsstream_host":    {"cmd/desktop/bad.m", "void f(void) { [NSStream getStreamsToHostWithName:h port:443 inputStream:&i outputStream:&o]; }\n", "getStreamsToHostWithName"},
		"c_getaddrinfo":         {"internal/secrets/bad.c", "int f(void) { return getaddrinfo(\"x\", 0, 0, 0); }\n", "getaddrinfo"},
		"c_fork":                {"internal/secrets/bad.c", "int f(void) { return fork(); }\n", "fork"},
		"c_vfork":               {"internal/secrets/bad.c", "int f(void) { return vfork(); }\n", "vfork"},
		"c_execv":               {"internal/secrets/bad.c", "int f(char **a) { return execv(a[0], a); }\n", "execv"},
		"c_execle":              {"internal/secrets/bad.c", "int f(char **e) { return execle(\"/bin/sh\", \"sh\", 0, e); }\n", "execle"},
		"c_posix_spawnp":        {"cmd/desktop/bad.m", "int f(void) { return posix_spawnp(&p, \"sh\", 0, 0, a, e); }\n", "posix_spawnp"},
		"c_dlopen":              {"cmd/desktop/bad.m", "void *f(void) { return dlopen(\"/tmp/x.dylib\", 1); }\n", "dlopen"},
		"c_dlsym":               {"internal/secrets/bad.c", "void *f(void *h) { return dlsym(h, \"x\"); }\n", "dlsym"},
		"cpp_socket":            {"cmd/desktop/bad.cpp", "int f() { return socket(2, 1, 0); }\n", "socket"},
		"objc_applescript":      {"cmd/desktop/bad.m", "void f(void) { [[NSAppleScript alloc] initWithSource:s]; }\n", "NSAppleScript"},
		"swift_process":         {"cmd/desktop/bad.swift", "let p = Process()\n", "Process"},
		"swift_process_run":     {"cmd/desktop/bad.swift", "try Process.run(url, arguments: [])\n", "Process.run"},
		"swift_foundation_proc": {"cmd/desktop/bad.swift", "let p = Foundation.Process\n", "Foundation.Process"},
		"objc_url_read":         {"cmd/desktop/bad.m", "void f(void) { [NSData dataWithContentsOfURL:[NSURL URLWithString:@\"https://x.example\"]]; }\n", "dataWithContentsOfURL"},
		"objc_string_url_read":  {"internal/secrets/bad.m", "void f(void) { [NSString stringWithContentsOfURL:u encoding:4 error:nil]; }\n", "stringWithContentsOfURL"},
		"c_raw_syscall":         {"internal/secrets/bad.c", "long f(void) { return syscall(SYS_socket, 2, 1, 0); }\n", "syscall"},
		"c_forkpty":             {"internal/secrets/bad.c", "int f(void) { return forkpty(&m, 0, 0, 0); }\n", "forkpty"},
		"objc_workspace":        {"cmd/desktop/bad.m", "void f(void) { [[NSWorkspace sharedWorkspace] openURL:u]; }\n", "NSWorkspace"},
		"c_lsopen":              {"cmd/desktop/bad.c", "void f(void) { LSOpenCFURLRef(u, 0); }\n", "LSOpenCFURLRef"},
		"c_g_spawn":             {"internal/secrets/bad.c", "void f(void) { g_spawn_command_line_async(\"sh\", 0); }\n", "g_spawn_command_line_async"},
		"c_g_subprocess":        {"internal/secrets/bad.c", "void f(void) { g_subprocess_new(0, 0, \"sh\", 0); }\n", "g_subprocess_new"},
		"c_gtk_show_uri":        {"cmd/desktop/bad.c", "void f(void) { gtk_show_uri(0, u, 0); }\n", "gtk_show_uri"},
		"c_g_app_info_launch":   {"cmd/desktop/bad.c", "void f(void) { g_app_info_launch_default_for_uri(u, 0, 0); }\n", "g_app_info_launch_default_for_uri"},
		"c_gsocket":             {"cmd/desktop/bad.c", "void f(void) { g_socket_client_connect_to_host(c, h, 443, 0, 0); }\n", "g_socket_client_connect_to_host"},
		"inl_socket":            {"cmd/desktop/bad.inl", "int f() { return socket(2, 1, 0); }\n", "socket"},
		"cgo_preamble_dlopen":   {"internal/secrets/bad_cgo.go", "package secrets\n\n/*\n#include <dlfcn.h>\nstatic void *f(void) { return dlopen(\"/tmp/x\", 1); }\n*/\nimport \"C\"\n", "dlopen"},
		"cgo_line_preamble":     {"internal/secrets/bad2_cgo.go", "package secrets\n\n// #include <sys/socket.h>\n// static int f(void) { return socket(2, 1, 0); }\nimport \"C\"\n", "socket"},
	} {
		t.Run(name, func(t *testing.T) {
			vs := checkFixture(t, map[string]string{
				"internal/core/x.go": "package core\n",
				tc.file:              tc.body,
			})
			assertHasRule(t, vs, "native-capability", tc.want)
		})
	}
	// Comments mentioning forbidden symbols must not false-positive.
	vs := checkFixture(t, map[string]string{
		"internal/core/x.go": "package core\n",
		"cmd/desktop/ok.m":   "// Never call NSURLSession or socket(AF_INET, 1, 0).\n/* NSTask and system(\"x\") forbidden */\nint ok(void) { return 0; }\n",
	})
	assertNoViolations(t, vs)

	// Common words that are forbidden only as calls, and Process outside Swift, stay allowed.
	vs = checkFixture(t, map[string]string{
		"internal/core/x.go":    "package core\n",
		"cmd/desktop/ok2.m":     "int fork_count; const char *system_name = \"fork\"; NSProcessInfo *info;\n",
		"cmd/desktop/ok3.swift": "let processInfo = ProcessInfo.processInfo\nlet forkCount = 0\n",
	})
	assertNoViolations(t, vs)
}

// A Go plugin loads code at run time that no check has seen (VHA-027), and the raw
// syscall variants are banned with the others.
func TestPlantedPluginAndRawSyscallVariantsAreCaught(t *testing.T) {
	vs := checkFixture(t, map[string]string{
		"internal/core/p.go": "package core\nimport \"plugin\"\nvar _ = plugin.Open\n",
	})
	assertHasRule(t, vs, "no-process-exec", "plugin")

	for _, sym := range []string{"SyscallN", "Syscall9", "RawSyscallN", "Sendmsg", "Recvmsg"} {
		if !forbiddenExecSyms["syscall"][sym] || !forbiddenExecSyms["golang.org/x/sys/unix"][sym] {
			t.Errorf("%s is not banned in syscall and golang.org/x/sys/unix", sym)
		}
	}
	vs = checkFixture(t, map[string]string{
		"internal/core/s.go": "package core\nimport \"syscall\"\nfunc f() { _, _, _ = syscall.RawSyscall6(0, 0, 0, 0, 0, 0, 0) }\n",
	})
	assertHasRule(t, vs, "no-process-exec", "syscall.RawSyscall6")
}

// Cross-platform Linux files (both non-cgo via GOOS=linux and cgo via AST scan) are checked
// even when archtest runs on macOS (TOB-37).
func TestCrossPlatformLinuxViolationsAreCaughtOnAnyHost(t *testing.T) {
	t.Run("linux_non_cgo_via_env", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/core/ok.go": "package core\nvar OK = 1\n",
			"internal/core/bad_linux.go": `//go:build linux

package core

import "os/exec"

func bad() { _ = exec.Command("true") }
`,
		})
		vs, err := Check(Options{
			Dir:        dir,
			ModulePath: "accesslayer",
			BuildFlags: []string{"-tags=purego"},
			Env:        []string{"GOOS=linux", "GOARCH=amd64", "CGO_ENABLED=0"},
		})
		if err != nil {
			t.Fatalf("Check(linux/amd64): %v", err)
		}
		assertHasRule(t, vs, "no-process-exec", "os/exec")
	})

	t.Run("linux_cgo_file_checked_when_unloaded", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/core/ok.go":   "package core\nvar OK = 1\n",
			"internal/egress/e.go":  "package egress\nvar E = 1\n",
			"internal/secrets/s.go": "package secrets\nvar S = 1\n",
			"internal/secrets/bad_linux.go": `//go:build linux

package secrets

import "C"
import (
	n "net"
	"os/exec"
	"syscall"
	"accesslayer/internal/egress"
)

var _ = egress.E
func bad() {
	_ = exec.Command("true")
	_, _ = n.Dial("tcp", "1.1.1.1:443")
	_, _ = n.Listen("tcp", "0.0.0.0:9999")
	_, _ = syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
}
`,
			"internal/core/bad_cgo_linux.go": `//go:build linux

package core

import "C"
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "no-process-exec", "internal/secrets")
		assertHasRule(t, vs, "no-process-exec", "syscall.Socket")
		assertHasRule(t, vs, "outbound-network", "net.Dial")
		assertHasRule(t, vs, "listener-restriction", "net.Listen")
		assertHasRule(t, vs, "package-dag", "internal/egress")
		assertHasRule(t, vs, "cgo-allowlist", "internal/core")
	})
}

func TestHiddenWorktreesAreOutsideSourceScan(t *testing.T) {
	vs := checkFixture(t, map[string]string{
		"internal/core/x.go":              "package core\n",
		".worktrees/copy/cmd/desktop/x.m": "void f(void) { socket(1, 1, 0); }\n",
		".claude/worktrees/copy/x.s":      "assembly copy\n",
	})
	assertNoViolations(t, vs)
}

func TestPlantedViolationsAreCaught(t *testing.T) {
	// DA-100: the Morpho domain encodes calls; it never reaches the network itself.
	t.Run("package_dag_morpho_imports_egress", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/egress/e.go": "package egress\nvar E = 1\n",
			"internal/morpho/m.go": "package morpho\nimport \"accesslayer/internal/egress\"\nvar _ = egress.E\n",
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "package-dag", "internal/egress")
	})

	// DA-99: the watcher's logic reads the chain only through the Source the app passes in.
	t.Run("package_dag_watch_imports_egress", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/egress/e.go": "package egress\nvar E = 1\n",
			"internal/watch/w.go":  "package watch\nimport \"accesslayer/internal/egress\"\nvar _ = egress.E\n",
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "package-dag", "internal/egress")
	})

	t.Run("package_dag_model_imports_secrets", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/secrets/s.go":      "package secrets\nvar X = 1\n",
			"internal/model/openai/m.go": "package openai\nimport \"accesslayer/internal/secrets\"\nvar _ = secrets.X\n",
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "package-dag", "internal/secrets")
	})

	t.Run("package_dag_model_is_pure_and_adapters_import_model_but_not_store", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/store/s.go":        "package store\nvar X = 1\n",
			"internal/core/c.go":         "package core\nvar C = 1\n",
			"internal/egress/e.go":       "package egress\nvar E = 1\n",
			"internal/model/m.go":        "package model\nimport (\n\t\"accesslayer/internal/core\"\n\t\"accesslayer/internal/egress\"\n)\nvar M = core.C + egress.E\n",
			"internal/model/openai/o.go": "package openai\nimport (\n\t\"accesslayer/internal/model\"\n\t\"accesslayer/internal/store\"\n)\nvar _ = model.M + store.X\n",
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		want := map[string]bool{
			`internal/model -> "internal/core"`:         false,
			`internal/model -> "internal/egress"`:       false,
			`internal/model/openai -> "internal/store"`: false,
		}
		for _, v := range vs {
			matched := false
			for key := range want {
				pkg, imp, _ := strings.Cut(key, " -> ")
				if v.Rule == "package-dag" && v.Package == pkg && strings.Contains(v.Detail, imp) {
					want[key], matched = true, true
				}
			}
			if !matched {
				t.Errorf("unexpected violation: %v", v)
			}
		}
		for key, seen := range want {
			if !seen {
				t.Errorf("violation not caught: %s; got %v", key, vs)
			}
		}
	})

	t.Run("package_dag_registry_imports_rpc", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"internal/chain/rpc/r.go":      "package rpc\nvar X = 1\n",
			"internal/chain/registry/g.go": "package registry\nimport \"accesslayer/internal/chain/rpc\"\nvar _ = rpc.X\n",
		})
		assertHasRule(t, vs, "package-dag", "internal/chain/rpc")
	})

	t.Run("package_dag_quote_imports_egress", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"internal/egress/e.go":      "package egress\nvar X = 1\n",
			"internal/chain/quote/q.go": "package quote\nimport \"accesslayer/internal/egress\"\nvar _ = egress.X\n",
		})
		assertHasRule(t, vs, "package-dag", "internal/egress")
	})

	t.Run("package_dag_paylink_imports_egress", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"internal/egress/e.go":        "package egress\nvar X = 1\n",
			"internal/chain/paylink/p.go": "package paylink\nimport \"accesslayer/internal/egress\"\nvar _ = egress.X\n",
		})
		assertHasRule(t, vs, "package-dag", "internal/egress")
	})

	t.Run("package_dag_ens_imports_egress", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"internal/egress/e.go":    "package egress\nvar X = 1\n",
			"internal/chain/ens/n.go": "package ens\nimport \"accesslayer/internal/egress\"\nvar _ = egress.X\n",
		})
		assertHasRule(t, vs, "package-dag", "internal/egress")
	})

	t.Run("package_dag_walletbridge_imports_store", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/store/s.go":        "package store\nvar X = 1\n",
			"internal/walletbridge/w.go": "package walletbridge\nimport \"accesslayer/internal/store\"\nvar _ = store.X\n",
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "package-dag", "internal/store")
	})

	// The bridge may use the payload type of internal/chain, but its callers pass the
	// registry in as decode.Targets and Labels: it never imports the registry itself.
	t.Run("package_dag_walletbridge_imports_registry", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"internal/chain/registry/g.go": "package registry\nvar X = 1\n",
			"internal/walletbridge/w.go":   "package walletbridge\nimport \"accesslayer/internal/chain/registry\"\nvar _ = registry.X\n",
		})
		assertHasRule(t, vs, "package-dag", "internal/chain/registry")
	})

	// Execution decodes typed calls, but it reaches the chain only through the
	// reader, simulator and observer that the app passes in.
	t.Run("package_dag_execution_imports_rpc", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"internal/chain/rpc/r.go": "package rpc\nvar X = 1\n",
			"internal/execution/e.go": "package execution\nimport \"accesslayer/internal/chain/rpc\"\nvar _ = rpc.X\n",
		})
		assertHasRule(t, vs, "package-dag", "internal/chain/rpc")
	})

	t.Run("outbound_network_aliased_dial_and_http_default_client", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/core/bad.go": `package core
import (
	n "net"
	h "net/http"
)
func bad() {
	_, _ = n.Dial("tcp", "1.1.1.1:443")
	_, _ = n.LookupIP("example.com")
	_, _ = h.Get("https://example.com")
	_ = h.DefaultClient
}
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "outbound-network", "net.Dial")
		assertHasRule(t, vs, "outbound-network", "net.LookupIP")
		assertHasRule(t, vs, "outbound-network", "net/http.Get")
		assertHasRule(t, vs, "outbound-network", "net/http.DefaultClient")
	})

	t.Run("listener_outside_walletbridge", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/core/listen.go": `package core
import (
	"net"
	"net/http"
)
func bad() {
	_, _ = net.Listen("tcp", "127.0.0.1:42871")
	_ = (&http.Server{Addr: ":9999"}).ListenAndServe()
}
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "listener-restriction", "net.Listen")
		assertHasRule(t, vs, "listener-restriction", "net/http.Server")
	})

	t.Run("listener_wrong_addr_or_indirect_inside_walletbridge", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/walletbridge/bad.go": `package walletbridge
import "net"
func bad1() { _, _ = net.Listen("tcp", "0.0.0.0:42871") }
func bad2() {
	fn := net.Listen
	_, _ = fn("tcp", "127.0.0.1:42871")
}
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "listener-restriction", "0.0.0.0:42871")
		assertHasRule(t, vs, "listener-restriction", "indirect reference")
	})

	// Proposal DA-140: the document reader helper listens on the port the helper host picked,
	// only on 127.0.0.1, and only through net.Listen on net.JoinHostPort with that constant host.
	t.Run("docreader_picked_port_listener_allowed", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"cmd/docreader/main.go": `package main
import (
	"net"
	"net/http"
	"os"
)
func main() {
	ln, _ := net.Listen("tcp", net.JoinHostPort("127.0.0.1", os.Args[1]))
	_ = (&http.Server{}).Serve(ln)
}
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		for _, v := range vs {
			if v.Package == "cmd/docreader" {
				t.Fatalf("unexpected violation for the document reader: %+v", v)
			}
		}
	})

	t.Run("docreader_listener_exemption_is_narrow", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"cmd/docreader/main.go": `package main
import (
	"net"
	"net/http"
	"os"
)
func main() {
	_, _ = net.Listen("tcp", net.JoinHostPort("0.0.0.0", os.Args[1]))
	_, _ = net.Listen("tcp", os.Args[2])
	listen := net.Listen
	_, _ = listen("tcp", "127.0.0.1:1")
	_ = http.ListenAndServe("127.0.0.1:2", nil)
}
`,
			"cmd/other/main.go": `package main
import (
	"net"
	"os"
)
func main() { _, _ = net.Listen("tcp", net.JoinHostPort("127.0.0.1", os.Args[1])) }
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "listener-restriction", `host="0.0.0.0"`)
		assertHasRule(t, vs, "listener-restriction", `host="" const=false`)
		assertHasRule(t, vs, "listener-restriction", "indirect reference to net.Listen is prohibited in cmd/docreader")
		assertHasRule(t, vs, "listener-restriction", "net/http.ListenAndServe")
		other := false
		for _, v := range vs {
			if v.Package == "cmd/other" && v.Rule == "listener-restriction" {
				other = true
			}
		}
		if !other {
			t.Fatal("a package other than cmd/docreader may listen on a picked port")
		}
	})

	t.Run("claude_companion_exec_and_fixed_listener_allowed", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"cmd/claude-companion/main.go": `package main
import (
	"net"
	"os/exec"
)
func main() {
	_ = exec.Command("claude")
	_, _ = net.Listen("tcp", "127.0.0.1:42874")
}
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		for _, v := range vs {
			if v.Package == "cmd/claude-companion" {
				t.Fatalf("unexpected violation for the companion: %+v", v)
			}
		}
	})

	t.Run("claude_companion_exemption_is_narrow", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"cmd/claude-companion/main.go": `package main
import (
	"net"
	"syscall"
)
func main() {
	_, _ = net.Listen("tcp", "0.0.0.0:42874")
	_, _ = syscall.ForkExec("/bin/true", nil, nil)
}
`,
			"cmd/other/main.go": `package main
import "os/exec"
func main() { _ = exec.Command("true") }
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "listener-restriction", "0.0.0.0:42874")
		assertHasRule(t, vs, "no-process-exec", "syscall.ForkExec")
		assertHasRule(t, vs, "no-process-exec", "cmd/other")
	})

	t.Run("process_exec_prohibition", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/core/exec.go": `package core
import (
	"os/exec"
	"syscall"
)
func bad() {
	_ = exec.Command("true")
	_, _ = syscall.ForkExec("/bin/true", nil, nil)
}
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "no-process-exec", "os/exec")
		assertHasRule(t, vs, "no-process-exec", "syscall.ForkExec")
	})

	t.Run("cgo_disallowed_package", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/core/cgo.go": "package core\n/*\nint x = 1;\n*/\nimport \"C\"\nfunc bad() int { return int(C.x) }\n",
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "cgo-allowlist", "internal/core")
	})

	t.Run("assembly_file_prohibited", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/core/ok.go": "package core\nvar X = 1\n",
			"internal/core/bad.s": "// planted assembly\n",
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "no-assembly", "assembly")
	})

	t.Run("go_linkname_prohibited", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/core/link.go": "package core\nimport _ \"unsafe\"\n//go:linkname foo runtime.nanotime\nfunc foo() int64\n",
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "no-linkname", "linkname")
	})

	t.Run("third_party_network_wrapper_prohibited", func(t *testing.T) {
		// Create a local stub module replaced as github.com/ethereum/go-ethereum/ethclient
		// so the planted fixture compiles 100% offline.
		stubDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(stubDir, "go.mod"), []byte("module github.com/ethereum/go-ethereum\n\ngo 1.26.5\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(stubDir, "ethclient"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stubDir, "ethclient", "client.go"), []byte("package ethclient\nvar Dial = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dir := writeFixtureModule(t, map[string]string{
			"go.mod": "module accesslayer\n\ngo 1.26.5\n\nrequire github.com/ethereum/go-ethereum v0.0.0\n\nreplace github.com/ethereum/go-ethereum => " + stubDir + "\n",
			"internal/chain/rpc/bad.go": `package rpc
import "github.com/ethereum/go-ethereum/ethclient"
var _ = ethclient.Dial
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "no-third-party-net", "ethclient")
	})

	t.Run("cgo_filename_substring_cannot_bypass_symbol_checks", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/core/helper_cgo_net.go": `package core
import (
	"net"
	"syscall"
)
func bypass() {
	_, _ = net.Dial("tcp", "1.1.1.1:443")
	_, _ = syscall.ForkExec("/bin/true", nil, nil)
}
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "outbound-network", "net.Dial")
		assertHasRule(t, vs, "no-process-exec", "syscall.ForkExec")
	})

	t.Run("walletbridge_method_and_func_value_listeners_caught", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/walletbridge/bad_values.go": `package walletbridge
import (
	"crypto/tls"
	"net"
	"net/http"
)
func badValues() {
	fn1 := http.ListenAndServe
	_ = fn1(":9999", nil)
	s := &http.Server{Addr: "0.0.0.0:9999"}
	fn2 := s.ListenAndServe
	_ = fn2()
	fn3 := net.ListenTCP
	_, _ = fn3("tcp", nil)
	fn4 := tls.Listen
	_, _ = fn4("tcp", "0.0.0.0:9999", nil)
}
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "listener-restriction", "net/http.ListenAndServe")
		assertHasRule(t, vs, "listener-restriction", "(*net/http.Server).ListenAndServe")
		assertHasRule(t, vs, "listener-restriction", "net.ListenTCP")
		assertHasRule(t, vs, "listener-restriction", "crypto/tls.Listen")
	})

	t.Run("syscall_socket_resolve_and_smtp_caught", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/core/sneaky.go": `package core
import (
	"net"
	"net/smtp"
	"syscall"
)
func sneaky() {
	_, _ = syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	_, _, _ = syscall.Syscall(0, 0, 0, 0)
	_, _ = net.ResolveIPAddr("ip", "example.com")
	_ = smtp.SendMail("127.0.0.1:25", nil, "a@b", nil, nil)
}
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "no-process-exec", "syscall.Socket")
		assertHasRule(t, vs, "no-process-exec", "syscall.Syscall")
		assertHasRule(t, vs, "outbound-network", "net.ResolveIPAddr")
		assertHasRule(t, vs, "outbound-network", "net/smtp.SendMail")
	})

	t.Run("long_line_before_go_linkname_caught", func(t *testing.T) {
		longPadding := strings.Repeat("a", 70*1024)
		dir := writeFixtureModule(t, map[string]string{
			"internal/core/longlink.go": "package core\nimport _ \"unsafe\"\nvar pad = \"" + longPadding + "\"\n//go:linkname foo runtime.nanotime\nfunc foo() int64\n",
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "no-linkname", "linkname")
	})

	t.Run("purego_build_tag_violation_caught", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/core/ok.go": "package core\nvar OK = 1\n",
			"internal/core/purego_bad.go": `//go:build purego

package core
import "os/exec"
func bad() { _ = exec.Command("true") }
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer", BuildFlags: []string{"-tags=purego"}})
		if err != nil {
			t.Fatalf("Check(purego): %v", err)
		}
		assertHasRule(t, vs, "no-process-exec", "os/exec")
	})

	t.Run("listener_wrong_addr_nonconst_or_indirect_inside_relay", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/chain/relay/bad.go": `package relay
import "net"
func badWrongPort() { _, _ = net.Listen("tcp", "127.0.0.1:42871") }
func badWildcard()  { _, _ = net.Listen("tcp", "0.0.0.0:42872") }
func badEphemeral() { _, _ = net.Listen("tcp", "127.0.0.1:0") }
func badNonConst() {
	addr := "127.0.0.1:42872"
	_, _ = net.Listen("tcp", addr)
}
func badIndirect() {
	fn := net.Listen
	_, _ = fn("tcp", "127.0.0.1:42872")
}
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "listener-restriction", "127.0.0.1:42871")
		assertHasRule(t, vs, "listener-restriction", "0.0.0.0:42872")
		assertHasRule(t, vs, "listener-restriction", "127.0.0.1:0")
		assertHasRule(t, vs, "listener-restriction", "const=false")
		assertHasRule(t, vs, "listener-restriction", "indirect reference")
	})

	t.Run("relay_method_and_func_value_listeners_caught", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/chain/relay/bad_values.go": `package relay
import (
	"crypto/tls"
	"net"
	"net/http"
)
func badValues() {
	fn1 := http.ListenAndServe
	_ = fn1(":42872", nil)
	s := &http.Server{Addr: "127.0.0.1:42872"}
	fn2 := s.ListenAndServe
	_ = fn2()
	fn3 := net.ListenTCP
	_, _ = fn3("tcp", nil)
	fn4 := tls.Listen
	_, _ = fn4("tcp", "127.0.0.1:42872", nil)
}
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "listener-restriction", "net/http.ListenAndServe")
		assertHasRule(t, vs, "listener-restriction", "(*net/http.Server).ListenAndServe")
		assertHasRule(t, vs, "listener-restriction", "net.ListenTCP")
		assertHasRule(t, vs, "listener-restriction", "crypto/tls.Listen")
	})

	t.Run("package_dag_relay_cannot_import_store_or_secrets", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/store/s.go":         "package store\nvar X = 1\n",
			"internal/secrets/sec.go":     "package secrets\nvar Y = 2\n",
			"internal/chain/relay/bad.go": "package relay\nimport (\n\t\"accesslayer/internal/store\"\n\t\"accesslayer/internal/secrets\"\n)\nvar _ = store.X + secrets.Y\n",
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "package-dag", "internal/store")
		assertHasRule(t, vs, "package-dag", "internal/secrets")
	})

	t.Run("golang_x_net_proxy_remains_prohibited_even_in_egress", func(t *testing.T) {
		stubDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(stubDir, "go.mod"), []byte("module golang.org/x/net\n\ngo 1.26.5\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(stubDir, "proxy"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stubDir, "proxy", "proxy.go"), []byte("package proxy\nvar Direct = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		dir := writeFixtureModule(t, map[string]string{
			"go.mod": "module accesslayer\n\ngo 1.26.5\n\nrequire golang.org/x/net v0.0.0\n\nreplace golang.org/x/net => " + stubDir + "\n",
			"internal/egress/bad_proxy.go": `package egress
import "golang.org/x/net/proxy"
var _ = proxy.Direct
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "no-third-party-net", "golang.org/x/net/proxy")
	})

	t.Run("package_dag_privacy_layer2_boundaries", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/store/s.go":            "package store\nvar X = 1\n",
			"internal/egress/e.go":           "package egress\nvar Y = 2\n",
			"internal/secrets/sec.go":        "package secrets\nvar Z = 3\n",
			"internal/privacy/vault/bad.go":  "package vault\nimport \"accesslayer/internal/store\"\nvar _ = store.X\n",
			"internal/privacy/screen/bad.go": "package screen\nimport (\n\t\"accesslayer/internal/store\"\n\t\"accesslayer/internal/egress\"\n)\nvar _ = store.X + egress.Y\n",
			"internal/privacy/thread/bad.go": "package thread\nimport (\n\t\"accesslayer/internal/egress\"\n\t\"accesslayer/internal/secrets\"\n)\nvar _ = egress.Y + secrets.Z\n",
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "package-dag", "internal/privacy/vault")
		assertHasRule(t, vs, "package-dag", "internal/privacy/screen")
		assertHasRule(t, vs, "package-dag", "internal/privacy/thread")
		assertHasRule(t, vs, "package-dag", "internal/egress")
		assertHasRule(t, vs, "package-dag", "internal/secrets")
	})

	t.Run("package_dag_turn_reaches_no_network_or_secrets", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/store/s.go":         "package store\nvar X = 1\n",
			"internal/model/m.go":         "package model\nvar M = 1\n",
			"internal/egress/e.go":        "package egress\nvar Y = 2\n",
			"internal/secrets/sec.go":     "package secrets\nvar Z = 3\n",
			"internal/model/openai/o.go":  "package openai\nvar O = 4\n",
			"internal/privacy/vault/v.go": "package vault\nvar V = 5\n",
			"internal/turn/ok.go":         "package turn\nimport (\n\t\"accesslayer/internal/model\"\n\t\"accesslayer/internal/store\"\n)\nvar _ = model.M + store.X\n",
			"internal/turn/bad.go":        "package turn\nimport (\n\t\"accesslayer/internal/egress\"\n\t\"accesslayer/internal/secrets\"\n\t\"accesslayer/internal/model/openai\"\n\t\"accesslayer/internal/privacy/vault\"\n)\nvar _ = egress.Y + secrets.Z + openai.O + vault.V\n",
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		want := map[string]bool{"internal/egress": false, "internal/secrets": false, "internal/model/openai": false, "internal/privacy/vault": false}
		for _, v := range vs {
			if v.Rule != "package-dag" || v.Package != "internal/turn" {
				t.Errorf("unexpected violation: %v", v)
				continue
			}
			matched := false
			for imp := range want {
				if strings.Contains(v.Detail, `"`+imp+`"`) {
					want[imp], matched = true, true
				}
			}
			if !matched {
				t.Errorf("unexpected internal/turn violation: %v", v)
			}
		}
		for imp, seen := range want {
			if !seen {
				t.Errorf("internal/turn -> %s not caught; got %v", imp, vs)
			}
		}
	})

	t.Run("package_dag_turntrace_reads_only_stored_rows", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"internal/core/c.go":        "package core\nvar C = 1\n",
			"internal/store/s.go":       "package store\nvar X = 1\n",
			"internal/model/m.go":       "package model\nvar M = 1\n",
			"internal/turn/t.go":        "package turn\nvar T = 1\n",
			"internal/egress/e.go":      "package egress\nvar Y = 2\n",
			"internal/app/a.go":         "package app\nimport \"accesslayer/internal/turntrace\"\nvar _ = turntrace.OK\n",
			"internal/turntrace/ok.go":  "package turntrace\nimport (\n\t\"accesslayer/internal/core\"\n\t\"accesslayer/internal/model\"\n\t\"accesslayer/internal/store\"\n\t\"accesslayer/internal/turn\"\n)\nvar OK = core.C + model.M + store.X + turn.T\n",
			"internal/turntrace/bad.go": "package turntrace\nimport \"accesslayer/internal/egress\"\nvar _ = egress.Y\n",
		})
		if len(vs) != 1 || vs[0].Rule != "package-dag" || vs[0].Package != "internal/turntrace" || !strings.Contains(vs[0].Detail, `"internal/egress"`) {
			t.Fatalf("want exactly internal/turntrace -> internal/egress, got %v", vs)
		}
	})

	// observeFixture is the offline layer with the imports it needs, plus extra files.
	observeFixture := func(extra map[string]string) map[string]string {
		files := map[string]string{
			"internal/core/c.go":             "package core\nvar C = 1\n",
			"internal/store/s.go":            "package store\nvar X = 1\n",
			"internal/model/m.go":            "package model\nvar M = 1\n",
			"internal/turn/t.go":             "package turn\nvar T = 1\n",
			"internal/privacy/secret/s.go":   "package secret\nvar S = 1\n",
			"internal/turntrace/tt.go":       "package turntrace\nimport \"accesslayer/internal/store\"\nvar TT = store.X\n",
			"internal/observe/store/r.go":    "package store\nimport s \"accesslayer/internal/store\"\nvar R = s.X\n",
			"internal/observe/replay/p.go":   "package replay\nimport (\n\t\"accesslayer/internal/model\"\n\tos \"accesslayer/internal/observe/store\"\n\t\"accesslayer/internal/store\"\n\t\"accesslayer/internal/turn\"\n\t\"accesslayer/internal/turntrace\"\n)\nvar P = model.M + os.R + store.X + turn.T + turntrace.TT\n",
			"internal/observe/report/o.go":   "package report\nimport (\n\t\"accesslayer/internal/observe/replay\"\n\tos \"accesslayer/internal/observe/store\"\n\t\"accesslayer/internal/turntrace\"\n)\nvar O = replay.P + os.R + turntrace.TT\n",
			"internal/observe/tripwire/w.go": "package tripwire\nimport \"accesslayer/internal/privacy/secret\"\nvar W = secret.S\n",
			"internal/observe/html/h.go":     "package html\nimport (\n\t\"accesslayer/internal/observe/tripwire\"\n\t\"accesslayer/internal/turntrace\"\n)\nvar H = tripwire.W + turntrace.TT\n",
			"internal/egress/e.go":           "package egress\nimport \"accesslayer/internal/core\"\nvar E = core.C\n",
			"internal/model/openai/a.go":     "package openai\nimport (\n\t\"accesslayer/internal/egress\"\n\t\"accesslayer/internal/model\"\n)\nvar A = egress.E + model.M\n",
			"internal/observe/fork/f.go":     "package fork\nimport (\n\t\"accesslayer/internal/core\"\n\t\"accesslayer/internal/egress\"\n\t\"accesslayer/internal/model\"\n\t\"accesslayer/internal/model/openai\"\n\t\"accesslayer/internal/observe/replay\"\n\t\"accesslayer/internal/observe/report\"\n\tos \"accesslayer/internal/observe/store\"\n\t\"accesslayer/internal/privacy/secret\"\n\t\"accesslayer/internal/store\"\n\t\"accesslayer/internal/turn\"\n\t\"accesslayer/internal/turntrace\"\n)\nvar F = core.C + egress.E + model.M + openai.A + replay.P + report.O + os.R + secret.S + store.X + turn.T + turntrace.TT\n",
			"internal/observe/promote/p.go":  "package promote\nimport (\n\tos \"accesslayer/internal/observe/store\"\n\t\"accesslayer/internal/turntrace\"\n)\nvar P = os.R + turntrace.TT\n",
			"internal/observe/otel/o.go":     "package otel\nimport (\n\tos \"accesslayer/internal/observe/store\"\n\t\"accesslayer/internal/store\"\n\t\"accesslayer/internal/turntrace\"\n)\nvar O = os.R + store.X + turntrace.TT\n",
			"cmd/inspect/main.go":            "package main\nimport (\n\t\"accesslayer/internal/observe/fork\"\n\th \"accesslayer/internal/observe/html\"\n\t\"accesslayer/internal/observe/otel\"\n\t\"accesslayer/internal/observe/promote\"\n\t\"accesslayer/internal/observe/replay\"\n\t\"accesslayer/internal/observe/report\"\n\tos \"accesslayer/internal/observe/store\"\n\t\"accesslayer/internal/observe/tripwire\"\n\t\"accesslayer/internal/turntrace\"\n)\nfunc main() { _ = fork.F + h.H + otel.O + promote.P + replay.P + report.O + os.R + tripwire.W + turntrace.TT }\n",
			"internal/chain/observe/co.go":   "package observe\nvar CO = 1\n",
			"internal/observed/x.go":         "package observed\nvar X = 1\n",
			"internal/observe_extra/x.go":    "package observe_extra\nvar X = 1\n",
			"cmd/helperhost/main.go":         "package main\nfunc main() {}\n",
			"cmd/scan-bundle/main.go":        "package main\nfunc main() {}\n",
			"cmd/claude-companion/main.go":   "package main\nfunc main() {}\n",
			"cmd/desktop/main.go":            "package main\nfunc main() {}\n",
			"internal/app/a.go":              "package app\nvar A = 1\n",
			"internal/observe/store/doc.go":  "package store\n",
		}
		for k, v := range extra {
			files[k] = v
		}
		return files
	}

	t.Run("observe_layer_and_inspect_import_only_their_entries", func(t *testing.T) {
		vs := checkFixture(t, observeFixture(nil))
		for _, v := range vs {
			// The two decoy packages are not in the import map; they only exist so the
			// prefix tests below can name them.
			if v.Package == "internal/observed" || v.Package == "internal/observe_extra" {
				continue
			}
			t.Errorf("unexpected violation: %v", v)
		}
	})

	t.Run("observe_offline_import_from_desktop_caught", func(t *testing.T) {
		vs := checkFixture(t, observeFixture(map[string]string{
			"cmd/desktop/main.go": "package main\nimport os \"accesslayer/internal/observe/store\"\nfunc main() { _ = os.R }\n",
		}))
		var got []Violation
		for _, v := range vs {
			if v.Rule == "observe-offline" {
				got = append(got, v)
			}
		}
		if len(got) != 1 || got[0].Package != "cmd/desktop" || !strings.Contains(got[0].Detail, `"internal/observe/store"`) {
			t.Fatalf("want exactly cmd/desktop -> internal/observe/store, got %v", vs)
		}
	})

	t.Run("observe_offline_import_from_every_command_and_app_caught", func(t *testing.T) {
		for _, pkg := range []string{"cmd/helperhost", "cmd/scan-bundle", "cmd/claude-companion", "internal/app", "internal/egress"} {
			name := "main"
			switch pkg {
			case "internal/app":
				name = "app"
			case "internal/egress":
				name = "egress"
			}
			vs := checkFixture(t, observeFixture(map[string]string{
				pkg + "/z.go": "package " + name + "\nimport \"accesslayer/internal/observe/report\"\nvar _ = report.O\n",
			}))
			if !slices.ContainsFunc(vs, func(v Violation) bool { return v.Rule == "observe-offline" && v.Package == pkg }) {
				t.Errorf("%s importing internal/observe/report: no observe-offline violation in %v", pkg, vs)
			}
		}
	})

	t.Run("chain_observe_and_lookalike_paths_are_not_the_offline_layer", func(t *testing.T) {
		vs := checkFixture(t, observeFixture(map[string]string{
			"cmd/desktop/main.go": "package main\nimport (\n\t\"accesslayer/internal/chain/observe\"\n\t\"accesslayer/internal/observe_extra\"\n\t\"accesslayer/internal/observed\"\n)\nfunc main() { _ = observe.CO + observed.X + observe_extra.X }\n",
			"internal/app/a.go":   "package app\nimport \"accesslayer/internal/chain/observe\"\nvar A = observe.CO\n",
		}))
		for _, v := range vs {
			if v.Rule == "observe-offline" {
				t.Errorf("a path that is not internal/observe tripped the rule: %v", v)
			}
		}
	})

	t.Run("observe_layer_stays_offline", func(t *testing.T) {
		vs := checkFixture(t, observeFixture(map[string]string{
			"internal/egress/e.go":         "package egress\nvar E = 1\n",
			"internal/observe/report/x.go": "package report\nimport \"accesslayer/internal/egress\"\nvar _ = egress.E\n",
			"internal/observe/html/x.go":   "package html\nimport \"os/exec\"\nvar _ = exec.Command\n",
			"cmd/inspect/x.go":             "package main\nimport \"net/http\"\nvar _ = http.Get\n",
		}))
		assertHasRule(t, vs, "package-dag", `"internal/egress"`)
		assertHasRule(t, vs, "no-process-exec", "internal/observe/html")
		assertHasRule(t, vs, "outbound-network", "net/http.Get")
	})

	t.Run("web_and_urlgate_isolation_enforced", func(t *testing.T) {
		dir := writeFixtureModule(t, map[string]string{
			"internal/store/s.go":   "package store\nvar X = 1\n",
			"internal/secrets/k.go": "package secrets\nvar Y = 2\n",
			"internal/egress/e.go":  "package egress\nvar Z = 3\n",
			"internal/urlgate/bad.go": `package urlgate
import (
	"net/http"
	"accesslayer/internal/egress"
)
func bad() {
	_, _ = http.Get("https://example.com")
	_ = egress.Z
}
`,
			"internal/web/bad.go": `package web
import (
	"net"
	"net/http"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)
func bad() {
	var _ http.Client
	_, _ = net.Dial("tcp", "1.1.1.1:443")
	_ = store.X + secrets.Y
}
`,
		})
		vs, err := Check(Options{Dir: dir, ModulePath: "accesslayer"})
		if err != nil {
			t.Fatalf("Check: %v", err)
		}
		assertHasRule(t, vs, "outbound-network", "net/http.Get")
		assertHasRule(t, vs, "package-dag", "internal/egress")
		assertHasRule(t, vs, "outbound-network", "net/http.Client")
		assertHasRule(t, vs, "outbound-network", "net.Dial")
		assertHasRule(t, vs, "package-dag", "internal/store")
		assertHasRule(t, vs, "package-dag", "internal/secrets")
	})

	t.Run("helperhost_exec_allowed", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"cmd/helperhost/x.go": "package main\nimport \"os/exec\"\nfunc main() { _ = exec.Command(\"/usr/bin/true\") }\n",
		})
		assertNoViolations(t, vs)
	})

	t.Run("exec_still_banned_in_app", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"internal/app/x.go": "package app\nimport \"os/exec\"\nfunc run() { _ = exec.Command(\"/usr/bin/true\") }\n",
		})
		assertHasRule(t, vs, "no-process-exec", "internal/app")
	})

	t.Run("helperhost_cgo_allowed", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"cmd/helperhost/x.go": "package main\n/*\nint x = 1;\n*/\nimport \"C\"\nfunc main() { _ = int(C.x) }\n",
		})
		assertNoViolations(t, vs)
	})

	t.Run("scanbundle_cgo_banned", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"cmd/scan-bundle/x.go": "package main\n/*\nint x = 1;\n*/\nimport \"C\"\nfunc main() { _ = int(C.x) }\n",
		})
		if len(vs) != 1 || vs[0].Rule != "cgo-allowlist" || vs[0].Package != "cmd/scan-bundle" {
			t.Fatalf("expected one cgo-allowlist violation for cmd/scan-bundle, got %v", vs)
		}
		if !strings.Contains(vs[0].Detail, "cmd/helperhost") {
			t.Errorf("cgo-allowlist detail does not name cmd/helperhost: %q", vs[0].Detail)
		}
	})

	t.Run("helperhost_listen_any_tcp_banned", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"cmd/helperhost/x.go": "package main\nimport \"net\"\nfunc main() { _, _ = net.Listen(\"tcp\", \"0.0.0.0:0\") }\n",
		})
		assertHasRule(t, vs, "helperhost-listener", "0.0.0.0:0")
	})

	t.Run("helperhost_listen_other_forms_banned", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"cmd/helperhost/x.go": `package main
import (
	"net"
	"net/http"
)
func bad(addr, p string) {
	_, _ = net.Listen("tcp", addr)
	_, _ = net.Listen("tcp4", "127.0.0.1:0")
	_, _ = net.Listen("unixpacket", p)
	fn := net.Listen
	_, _ = fn("unix", p)
	_, _ = net.ListenUnix("unix", nil)
	_ = http.Serve(nil, nil)
	_, _ = net.Listen("tcp", "127.0.0.1:8080")
}
func main() { bad("127.0.0.1:0", "/tmp/x.sock") }
`,
		})
		assertRuleAt(t, vs, "helperhost-listener", "x.go:7", "x.go:8", "x.go:9", "x.go:10", "x.go:14")
		assertRuleAt(t, vs, "listener-restriction", "x.go:12", "x.go:13")
	})

	t.Run("helperhost_listen_allowed", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"cmd/helperhost/x.go": `package main
import "net"
func listen(p string) {
	_, _ = net.Listen("unix", p)
	_, _ = net.Listen("tcp", "127.0.0.1:0")
}
func main() { listen("/tmp/x.sock") }
`,
		})
		assertNoViolations(t, vs)
	})

	t.Run("helperhost_dial_remote_banned", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"cmd/helperhost/x.go": `package main
import (
	"context"
	"net"
)
func dial(ctx context.Context, host string) {
	_, _ = (&net.Dialer{}).DialContext(ctx, "tcp", "example.com:443")
	_, _ = (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort("example.com", "443"))
	_, _ = (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort(host, "443"))
	_, _ = (&net.Dialer{}).DialContext(ctx, "udp", net.JoinHostPort("127.0.0.1", "53"))
}
func main() { dial(context.Background(), "example.com") }
`,
		})
		assertRuleAt(t, vs, "helperhost-loopback-dial", "x.go:7", "x.go:8", "x.go:9", "x.go:10")
	})

	t.Run("helperhost_dial_loopback_allowed", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"cmd/helperhost/x.go": `package main
import (
	"context"
	"net"
	"strconv"
)
func dial(ctx context.Context, p int) (net.Conn, error) {
	return (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(p)))
}
func main() { _, _ = dial(context.Background(), 1) }
`,
		})
		assertNoViolations(t, vs)
	})

	t.Run("helperhost_dialer_cannot_escape_the_checked_call", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			// nd is a *net.Dialer that is never named, so lines 16 to 20 test the
			// call checks without help from the type-name check.
			"cmd/helperhost/x.go": `package main
import (
	"context"
	"crypto/tls"
	"net"
	"net/netip"
)
type contextDialer interface {
	DialContext(ctx context.Context, network, address string) (net.Conn, error)
}
func bad(ctx context.Context) {
	var d net.Dialer
	var cd contextDialer = &d
	_, _ = cd.DialContext(ctx, "tcp", "example.com:443")
	nd := (&tls.Dialer{}).NetDialer
	_, _ = nd.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", "1"))
	fn := nd.DialContext
	_, _ = fn(ctx, "tcp", "example.com:443")
	_, _ = nd.Dial("tcp", "example.com:443")
	_, _ = nd.DialTCP(ctx, "tcp", netip.AddrPort{}, netip.AddrPort{})
}
func main() { bad(context.Background()) }
`,
		})
		assertRuleAt(t, vs, "helperhost-loopback-dial", "x.go:12", "x.go:16", "x.go:17", "x.go:19", "x.go:20")
	})

	t.Run("dialer_still_banned_in_app", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"internal/app/x.go": `package app
import (
	"context"
	"net"
)
func dial(ctx context.Context) {
	_, _ = (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", "1"))
}
`,
		})
		assertHasRule(t, vs, "outbound-network", "net.Dialer")
	})

	t.Run("helperhost_other_network_and_exec_paths_banned", func(t *testing.T) {
		stubDir := t.TempDir()
		if err := os.WriteFile(filepath.Join(stubDir, "go.mod"), []byte("module golang.org/x/net\n\ngo 1.26.5\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(stubDir, "proxy"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stubDir, "proxy", "proxy.go"), []byte("package proxy\nvar Direct = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		vs := checkFixture(t, map[string]string{
			"go.mod": "module accesslayer\n\ngo 1.26.5\n\nrequire golang.org/x/net v0.0.0\n\nreplace golang.org/x/net => " + stubDir + "\n",
			"cmd/helperhost/x.go": `package main
import (
	"net"
	"net/http"
	"syscall"

	"golang.org/x/net/proxy"
)
func bad() {
	_, _ = net.Dial("tcp", "127.0.0.1:1")
	var _ http.Client
	var _ http.Transport
	_ = proxy.Direct
	_, _ = syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	_, _ = syscall.ForkExec("/usr/bin/true", nil, nil)
}
func main() { bad() }
`,
		})
		assertHasRule(t, vs, "outbound-network", "net.Dial")
		assertHasRule(t, vs, "outbound-network", "net/http.Client")
		assertHasRule(t, vs, "outbound-network", "net/http.Transport")
		assertHasRule(t, vs, "no-third-party-net", "golang.org/x/net/proxy")
		assertHasRule(t, vs, "no-process-exec", "syscall.Socket")
		assertHasRule(t, vs, "no-process-exec", "syscall.ForkExec")
	})

	t.Run("helperhost_internal_import_banned", func(t *testing.T) {
		vs := checkFixture(t, map[string]string{
			"internal/core/c.go":  "package core\nvar C = 1\n",
			"cmd/helperhost/x.go": "package main\nimport \"accesslayer/internal/core\"\nfunc main() { _ = core.C }\n",
		})
		assertHasRule(t, vs, "package-dag", "internal/core")
	})
}
