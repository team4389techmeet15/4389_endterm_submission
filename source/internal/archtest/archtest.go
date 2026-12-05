// Package archtest enforces compile-time structural isolation and trust
// boundaries (DA-17, docs/design/access-layer-desktop.md §2) using type-aware
// package analysis (golang.org/x/tools/go/packages).
package archtest

import (
	"bufio"
	"bytes"
	"fmt"
	"go/ast"
	"go/build/constraint"
	"go/constant"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"golang.org/x/tools/go/packages"
)

// Violation describes one architectural invariant failure.
type Violation struct {
	Rule     string
	Package  string
	Position string
	Detail   string
}

func (v Violation) String() string {
	if v.Position != "" {
		return fmt.Sprintf("[%s] %s (%s): %s", v.Rule, v.Package, v.Position, v.Detail)
	}
	return fmt.Sprintf("[%s] %s: %s", v.Rule, v.Package, v.Detail)
}

// Options configures a structural architecture check over a Go module directory.
type Options struct {
	Dir        string
	ModulePath string
	BuildFlags []string
	// Env optionally overrides environment variables (such as GOOS/GOARCH/CGO_ENABLED)
	// appended to os.Environ() when loading packages.
	Env []string
	// Patterns defaults to []string{"./..."} when empty.
	Patterns []string
}

// Fixed loopback listeners permitted by DA-14 and DA-17. cmd/claude-companion is the
// user-started Claude Code relay proposed under A-08; it is never linked into the app.
var allowedFixedListeners = map[string]string{
	"internal/walletbridge": "127.0.0.1:42871",
	"internal/chain/relay":  "127.0.0.1:42872",
	"cmd/claude-companion":  "127.0.0.1:42874",
}

// pickedPortListeners are helper programs that the helper host starts on a loopback port it
// picked (Proposal DA-140). Each may listen only through a direct
// net.Listen("tcp", net.JoinHostPort("127.0.0.1", port)) with that constant host, and may
// serve the listener with net/http.Server. checkPickedPortListeners enforces it.
var pickedPortListeners = map[string]bool{"cmd/docreader": true}

// pickedPortSym reports whether a picked-port listener package may reference objPkg.objName.
func pickedPortSym(rel, objPkg, objName string) bool {
	return pickedPortListeners[rel] && ((objPkg == "net" && objName == "Listen") || (objPkg == "net/http" && objName == "Server"))
}

// helperHostPackage is the unsandboxed helper host app that starts the bundled
// services (proposed DA-17 amendment, docs/decisions.md). It listens and dials only
// in the forms that checkHelperHostListeners and checkHelperHostDials accept.
const helperHostPackage = "cmd/helperhost"

// processExecAllowedPackages may import os/exec. The raw process and socket
// symbols in forbiddenExecSyms stay banned there too. cmd/claude-companion is the
// separately built, user-started Claude Code companion (proposal DA-50); it runs the
// person's own claude CLI and nothing else.
var processExecAllowedPackages = map[string]bool{
	helperHostPackage:      true,
	"cmd/claude-companion": true,
}

// Forbidden outbound network & DNS symbols outside internal/egress.
var forbiddenOutboundSyms = map[string]map[string]bool{
	"net": {
		"Dial":            true,
		"DialTimeout":     true,
		"DialIP":          true,
		"DialTCP":         true,
		"DialUDP":         true,
		"DialUnix":        true,
		"Dialer":          true,
		"FileConn":        true,
		"Resolver":        true,
		"DefaultResolver": true,
		"LookupHost":      true,
		"LookupIP":        true,
		"LookupIPAddr":    true,
		"LookupAddr":      true,
		"LookupCNAME":     true,
		"LookupMX":        true,
		"LookupNS":        true,
		"LookupPort":      true,
		"LookupSRV":       true,
		"LookupTXT":       true,
		"LookupNetIP":     true,
		"ResolveIPAddr":   true,
		"ResolveTCPAddr":  true,
		"ResolveUDPAddr":  true,
	},
	"crypto/tls": {
		"Dial":           true,
		"DialWithDialer": true,
		"Dialer":         true,
		"Client":         true,
		"Server":         true,
	},
	"net/http": {
		"Client":           true,
		"Transport":        true,
		"DefaultClient":    true,
		"DefaultTransport": true,
		"Get":              true,
		"Post":             true,
		"PostForm":         true,
		"Head":             true,
	},
	"net/http/httputil": {
		"NewSingleHostReverseProxy": true,
		"ReverseProxy":              true,
		"ClientConn":                true,
		"NewClientConn":             true,
		"NewProxyClientConn":        true,
		"ServerConn":                true,
		"NewServerConn":             true,
	},
	"net/smtp": {
		"Dial":      true,
		"NewClient": true,
		"SendMail":  true,
	},
	"log/syslog": {
		"Dial":      true,
		"New":       true,
		"NewLogger": true,
	},
}

// Forbidden listener symbols outside allowed fixed-loopback listener packages.
var forbiddenListenSyms = map[string]map[string]bool{
	"net": {
		"Listen":         true,
		"ListenConfig":   true,
		"ListenTCP":      true,
		"ListenUDP":      true,
		"ListenIP":       true,
		"ListenUnix":     true,
		"ListenUnixgram": true,
		"ListenPacket":   true,
		"FileListener":   true,
		"FilePacketConn": true,
	},
	"crypto/tls": {
		"Listen":      true,
		"NewListener": true,
	},
	"net/http": {
		"Server":            true,
		"ListenAndServe":    true,
		"ListenAndServeTLS": true,
		"Serve":             true,
		"ServeTLS":          true,
	},
}

// Forbidden process-execution and raw-syscall/socket symbols across all production packages.
var forbiddenExecSyms = map[string]map[string]bool{
	"os": {
		"StartProcess": true,
	},
	"syscall": {
		"ForkExec":     true,
		"Exec":         true,
		"StartProcess": true,
		"Socket":       true,
		"Connect":      true,
		"Bind":         true,
		"Listen":       true,
		"Accept":       true,
		"Sendto":       true,
		"Recvfrom":     true,
		"Syscall":      true,
		"Syscall6":     true,
		"Syscall9":     true,
		"SyscallN":     true,
		"RawSyscall":   true,
		"RawSyscall6":  true,
		"RawSyscallN":  true,
		"Sendmsg":      true,
		"SendmsgN":     true,
		"Recvmsg":      true,
	},
	"golang.org/x/sys/unix": {
		"ForkExec":          true,
		"Exec":              true,
		"StartProcess":      true,
		"Socket":            true,
		"Connect":           true,
		"Bind":              true,
		"Listen":            true,
		"Accept":            true,
		"Sendto":            true,
		"Recvfrom":          true,
		"Syscall":           true,
		"Syscall6":          true,
		"Syscall9":          true,
		"SyscallN":          true,
		"SyscallNoError":    true,
		"RawSyscall":        true,
		"RawSyscall6":       true,
		"RawSyscallN":       true,
		"RawSyscallNoError": true,
		"Sendmsg":           true,
		"SendmsgN":          true,
		"Recvmsg":           true,
	},
}

// Explicitly forbidden third-party network client/wrapper packages.
var forbiddenThirdPartyNetPrefixes = []string{
	"github.com/ethereum/go-ethereum/ethclient",
	"github.com/ethereum/go-ethereum/rpc",
	// DA-64 allows accounts/abi for encoding only; its contract bindings reach the network.
	"github.com/ethereum/go-ethereum/accounts/abi/bind",
	"github.com/ethereum/go-ethereum/p2p",
	"github.com/ethereum/go-ethereum/graphql",
	"github.com/ethereum/go-ethereum/node",
	"github.com/ethereum/go-ethereum/les",
	"golang.org/x/net/proxy",
	"golang.org/x/net/http2",
	"golang.org/x/net/websocket",
	"golang.org/x/net/webdav",
	"google.golang.org/grpc",
	"nhooyr.io/websocket",
	"github.com/gorilla/websocket",
	"github.com/coder/websocket",
	"github.com/go-resty/",
	"github.com/valyala/fasthttp",
}

// Authorized non-stdlib third-party dependency prefixes for production packages (DA-00..DA-20).
var allowedThirdPartyPrefixes = []string{
	"modernc.org/sqlite",
	"github.com/ethereum/go-ethereum/common",
	"github.com/ethereum/go-ethereum/core/types",
	"github.com/ethereum/go-ethereum/crypto",
	// DA-64: ABI encoding and decoding of contract calls (docs/design/contract-calls.md).
	"github.com/ethereum/go-ethereum/accounts/abi",
	"golang.org/x/text/",
	"golang.org/x/net/html",
	"golang.org/x/net/idna",
	"golang.org/x/crypto/sha3",
	// DA-120 (Proposed): the WalletConnect envelope cipher. golang.org/x/crypto is already a
	// module requirement; the standard library keeps its ChaCha20-Poly1305 internal.
	"golang.org/x/crypto/chacha20poly1305",
	// DA-50: ENSIP-15 name normalization (pure Go, no network).
	"github.com/adraffy/go-ens-normalize/",
}

// Third-party prefixes that only internal/docread may import.
var documentReaderPrefixes = []string{
	"github.com/no-one9999/goliteparse",
	"github.com/tetratelabs/wazero",
}

// Allowed internal-package imports per production package (relative to ModulePath).
var allowedInternalImports = map[string]map[string]bool{
	"internal/core":   {},
	"internal/calc":   {},
	"internal/egress": {"internal/core": true},
	"internal/store":  {"internal/core": true},
	"internal/store/executionstore": {
		"internal/attempt": true, "internal/chain/observe": true, "internal/core": true,
		"internal/execution": true, "internal/grants": true, "internal/record": true,
		"internal/session": true, "internal/store": true,
		"internal/chain":       true,
		"internal/egress":      true,
		"internal/chain/build": true,
	},
	"internal/secrets":      {},
	"internal/walletbridge": {"internal/chain": true, "internal/chain/decode": true, "internal/core": true},
	"internal/record":       {"internal/chain": true, "internal/core": true},
	"internal/permission":   {"internal/chain": true, "internal/core": true},
	"internal/attempt":      {"internal/core": true, "internal/permission": true, "internal/record": true},
	"internal/session": {
		"internal/chain": true, "internal/chain/build": true, "internal/chain/decode": true, "internal/chain/read": true,
		"internal/chain/registry": true, "internal/chain/rpc": true, "internal/core": true, "internal/secrets": true,
	},
	"internal/execution": {
		"internal/attempt": true, "internal/chain": true, "internal/chain/build": true,
		"internal/chain/decode":   true,
		"internal/chain/disclose": true, "internal/chain/observe": true, "internal/chain/preflight": true,
		"internal/chain/read": true, "internal/chain/registry": true,
		"internal/chain/sim": true, "internal/chain/track": true, "internal/core": true, "internal/permission": true,
		"internal/record": true, "internal/walletbridge": true,
	},
	"internal/grants": {
		"internal/chain": true, "internal/chain/build": true, "internal/chain/decode": true,
		"internal/chain/preflight": true, "internal/chain/read": true, "internal/chain/registry": true,
		"internal/chain/sim": true, "internal/core": true, "internal/permission": true, "internal/session": true,
		"internal/walletbridge": true,
	},
	"internal/privacy/secret": {},
	"internal/privacy/guard":  {"internal/core": true, "internal/privacy/secret": true},
	"internal/privacy/vault":  {"internal/core": true},
	"internal/privacy/screen": {"internal/core": true, "internal/privacy/secret": true, "internal/privacy/vault": true},
	"internal/privacy/thread": {"internal/core": true, "internal/privacy/screen": true, "internal/privacy/vault": true, "internal/store": true},
	"internal/privacy/detect": {"internal/egress": true},
	"internal/urlgate":        {},
	"internal/web": {
		"internal/core":    true,
		"internal/egress":  true,
		"internal/urlgate": true,
	},
	"internal/chain":          {"internal/core": true},
	"internal/chain/registry": {"internal/core": true},
	// Contract inspection and Sourcify parsing: chain and network reads come in through
	// interfaces (docs/design/contract-calls.md).
	"internal/chain/abi":       {"internal/core": true},
	"internal/chain/rpc":       {"internal/egress": true},
	"internal/chain/read":      {"internal/chain/registry": true, "internal/chain/rpc": true, "internal/core": true, "internal/egress": true},
	"internal/chain/relay":     {"internal/core": true, "internal/egress": true},
	"internal/chain/build":     {"internal/chain": true, "internal/chain/registry": true, "internal/core": true},
	"internal/chain/decode":    {"internal/chain": true, "internal/chain/registry": true, "internal/core": true},
	"internal/chain/disclose":  {"internal/core": true},
	"internal/chain/query":     {"internal/chain/decode": true, "internal/chain/read": true, "internal/chain/registry": true, "internal/core": true},
	"internal/chain/preflight": {"internal/chain": true, "internal/chain/build": true, "internal/chain/decode": true, "internal/chain/read": true, "internal/chain/registry": true, "internal/core": true},
	"internal/chain/sim": {
		"internal/lending":         true,
		"internal/chain":           true,
		"internal/chain/decode":    true,
		"internal/chain/preflight": true,
		"internal/chain/read":      true,
		"internal/chain/registry":  true,
		"internal/chain/relay":     true,
		"internal/chain/rpc":       true,
		"internal/core":            true,
		"internal/egress":          true,
		"internal/staking":         true,
		"internal/flash":           true,
		"internal/xchain":          true,
		"internal/cctp":            true,
	},
	"internal/chain/quote":   {"internal/chain/decode": true, "internal/chain/read": true, "internal/chain/registry": true, "internal/core": true},
	"internal/chain/price":   {"internal/chain/registry": true, "internal/core": true},
	"internal/chain/paylink": {"internal/core": true},
	"internal/chain/ens":     {"internal/chain/read": true, "internal/core": true},
	// DA-52: Railgun key derivation and 0zk parsing are pure: no network, store or secrets.
	"internal/railgun": {"internal/core": true},
	// DA-51: the x402 client codec is pure: no network, store or secrets.
	"internal/x402":          {"internal/chain/build": true, "internal/chain/decode": true, "internal/chain/registry": true, "internal/core": true},
	"internal/chain/track":   {"internal/chain": true, "internal/chain/read": true, "internal/chain/registry": true, "internal/core": true},
	"internal/chain/observe": {"internal/attempt": true, "internal/chain": true, "internal/chain/read": true, "internal/chain/track": true, "internal/core": true},
	// Trading (DA-84): pure price math and the Uniswap V3 adapter. Neither
	// opens connections; venue reads go through a caller such as *read.ReadPass.
	"internal/lending": {"internal/core": true},
	"internal/staking": {"internal/core": true},
	"internal/flash":   {"internal/core": true, "internal/chain/registry": true},
	// The canonical bridge and CCTP addresses come from the Sepolia protocol list (C13).
	"internal/xchain": {"internal/core": true, "internal/chain/registry": true},
	"internal/cctp":   {"internal/core": true, "internal/chain/registry": true},
	"internal/gmx":    {"internal/core": true},
	"internal/cards":  {},
	"internal/lp":     {"internal/core": true, "internal/chain/registry": true},
	// DA-99: the contract watcher's logic is pure: no network, store, secrets or UI.
	"internal/watch": {"internal/core": true},
	// DA-100: the Morpho domain is pure: pinned markets and vaults, builders, and math.
	"internal/morpho":      {"internal/core": true},
	"internal/trade/price": {},
	"internal/trade/pnl":   {},
	"internal/trade/order": {"internal/trade/price": true},
	"internal/trade/venue": {"internal/chain/registry": true, "internal/core": true, "internal/trade/price": true},
	"internal/model":       {},
	"internal/capflow":     {"internal/model": true},
	"internal/turn":        {"internal/capflow": true, "internal/model": true, "internal/store": true},
	// DA-62 (Proposed): the shared trace model is pure and reads only stored rows.
	"internal/turntrace": {"internal/core": true, "internal/model": true, "internal/store": true, "internal/turn": true},
	"internal/docread":   {},
	// Proposal DA-140: the protocol of the document reader helper.
	"internal/docread/remote": {"internal/docread": true},
	"internal/docfields":      {"internal/core": true},
	"internal/app": {
		"internal/capflow":              true,
		"internal/docread":              true,
		"internal/docread/remote":       true,
		"internal/docfields":            true,
		"internal/calc":                 true,
		"internal/cards":                true,
		"internal/chain/abi":            true,
		"internal/chain/read":           true,
		"internal/chain/rpc":            true,
		"internal/core":                 true,
		"internal/egress":               true,
		"internal/model":                true,
		"internal/model/openai":         true,
		"internal/privacy/screen":       true,
		"internal/privacy/thread":       true,
		"internal/privacy/detect":       true,
		"internal/secrets":              true,
		"internal/store":                true,
		"internal/turn":                 true,
		"internal/turntrace":            true,
		"internal/attempt":              true,
		"internal/chain":                true,
		"internal/chain/build":          true,
		"internal/chain/decode":         true,
		"internal/chain/ens":            true,
		"internal/chain/observe":        true,
		"internal/chain/paylink":        true,
		"internal/chain/price":          true,
		"internal/x402":                 true,
		"internal/railgun":              true,
		"internal/chain/query":          true,
		"internal/chain/quote":          true,
		"internal/chain/registry":       true,
		"internal/chain/relay":          true,
		"internal/chain/sim":            true,
		"internal/execution":            true,
		"internal/grants":               true,
		"internal/permission":           true,
		"internal/record":               true,
		"internal/session":              true,
		"internal/store/executionstore": true,
		"internal/urlgate":              true,
		"internal/walletbridge":         true,
		"internal/web":                  true,
		"internal/privacy/vault":        true,
		"internal/trade/pnl":            true,
		"internal/trade/order":          true,
		"internal/trade/price":          true,
		"internal/trade/venue":          true,
		"internal/lending":              true,
		"internal/staking":              true,
		"internal/flash":                true,
		"internal/xchain":               true,
		"internal/cctp":                 true,
		"internal/gmx":                  true,
		"internal/lp":                   true,
		"internal/watch":                true,
		"internal/morpho":               true,
	},
	"frontend": {},
	// Proposal (docs/design/mobile.md): the shared app dependencies of every shell, and the
	// mobile core, which composes app.API like cmd/desktop, with WalletConnect in place of the
	// wallet browser (DA-120) and no simulator relay.
	"internal/appdeps": {
		"internal/app": true, "internal/chain/read": true, "internal/core": true, "internal/egress": true,
		"internal/privacy/guard": true, "internal/store": true, "internal/walletbridge": true,
	},
	"cmd/mobile": {
		"frontend": true, "internal/app": true, "internal/appdeps": true, "internal/chain/relay": true, "internal/core": true,
		"internal/egress": true, "internal/secrets": true, "internal/store": true, "internal/walletbridge": true, "internal/walletconnect": true,
	},
	"cmd/scan-bundle":      {},
	helperHostPackage:      {},
	"cmd/claude-companion": {},
	// Proposal DA-140: the sandboxed document reader helper.
	"cmd/docreader":          {"internal/docread": true, "internal/docread/remote": true},
	"internal/walletconnect": {"internal/core": true},
	// DA-62 (Proposed): the offline inspector reads a database read-only and opens no socket.
	"cmd/inspect": {
		"internal/observe/fork": true, "internal/observe/html": true, "internal/observe/otel": true, "internal/observe/promote": true,
		"internal/observe/replay": true, "internal/observe/report": true, "internal/observe/store": true, "internal/observe/tripwire": true,
		"internal/turntrace": true,
	},
	"internal/observe/store": {"internal/store": true},
	"internal/observe/replay": {
		"internal/model": true, "internal/observe/store": true, "internal/store": true, "internal/turn": true, "internal/turntrace": true,
	},
	"internal/observe/report":   {"internal/observe/replay": true, "internal/observe/store": true, "internal/turntrace": true},
	"internal/observe/html":     {"internal/observe/tripwire": true, "internal/turntrace": true},
	"internal/observe/tripwire": {"internal/privacy/secret": true},
	"internal/observe/promote":  {"internal/observe/store": true, "internal/turntrace": true},
	"internal/observe/otel":     {"internal/observe/store": true, "internal/store": true, "internal/turntrace": true},
	// PR O3: a fork reaches a model only through internal/model/openai and internal/egress.
	"internal/observe/fork": {
		"internal/core": true, "internal/egress": true, "internal/model": true, "internal/model/openai": true,
		"internal/observe/replay": true, "internal/observe/report": true, "internal/observe/store": true,
		"internal/privacy/secret": true, "internal/store": true, "internal/turn": true, "internal/turntrace": true,
	},
}

// isObservePackage reports whether rel is the offline layer of cmd/inspect: internal/observe
// or a package under it. The match is exact, so internal/chain/observe, a production
// package, is not part of it.
func isObservePackage(rel string) bool {
	return rel == "internal/observe" || strings.HasPrefix(rel, "internal/observe/")
}

// mayImportObserve reports whether rel may import the offline layer: only the layer itself
// and cmd/inspect. Every other package is refused, cmd/desktop, cmd/helperhost,
// cmd/scan-bundle and cmd/claude-companion included, so the exemption of cmd/desktop from the
// import map does not reach the offline layer.
func mayImportObserve(rel string) bool {
	return rel == "cmd/inspect" || isObservePackage(rel)
}

// Packages permitted to use cgo (import "C").
var cgoAllowedPackages = map[string]bool{
	"cmd/desktop":      true,
	"internal/secrets": true,
	helperHostPackage:  true,
	// The mobile core is a C archive that the native mobile shell links (docs/design/mobile.md).
	"cmd/mobile": true,
}

// Check loads all production packages under opts.Dir and returns every
// architecture/security invariant violation found.
func Check(opts Options) ([]Violation, error) {
	if opts.Dir == "" {
		return nil, fmt.Errorf("archtest: Dir is required")
	}
	if opts.ModulePath == "" {
		opts.ModulePath = "accesslayer"
	}
	patterns := opts.Patterns
	if len(patterns) == 0 {
		patterns = []string{"./..."}
	}

	var violations []Violation

	// 1. Repository-wide assembly file prohibition (zero .s / .S files) and native C/ObjC/Swift checks.
	asmViolations, err := checkNoAssemblyFiles(opts.Dir)
	if err != nil {
		return nil, err
	}
	violations = append(violations, asmViolations...)
	nativeViolations, err := checkNativeSources(opts.Dir)
	if err != nil {
		return nil, err
	}
	violations = append(violations, nativeViolations...)

	// 2. Load type-checked production packages (Tests: false).
	cfg := &packages.Config{
		Mode: packages.NeedName |
			packages.NeedFiles |
			packages.NeedCompiledGoFiles |
			packages.NeedImports |
			packages.NeedTypes |
			packages.NeedTypesInfo |
			packages.NeedSyntax |
			packages.NeedModule,
		Dir:        opts.Dir,
		Tests:      false,
		BuildFlags: opts.BuildFlags,
	}
	if len(opts.Env) > 0 {
		cfg.Env = append(os.Environ(), opts.Env...)
	}
	pkgs, err := packages.Load(cfg, patterns...)
	if err != nil {
		return nil, fmt.Errorf("archtest: load packages: %w", err)
	}

	for _, pkg := range pkgs {
		if len(pkg.Errors) > 0 {
			var errs []string
			for _, e := range pkg.Errors {
				errs = append(errs, e.Error())
			}
			return nil, fmt.Errorf("archtest: package %s failed to load: %s", pkg.PkgPath, strings.Join(errs, "; "))
		}
	}

	loadedFiles := make(map[string]bool)
	for _, pkg := range pkgs {
		for _, gf := range pkg.GoFiles {
			loadedFiles[filepath.Clean(gf)] = true
		}
		rel := relPkgPath(pkg.PkgPath, opts.ModulePath)
		if rel == "internal/archtest" {
			continue
		}
		violations = append(violations, checkPackage(pkg, rel, opts.ModulePath)...)
	}

	// 3. Inspect production platform-specific Go files not loaded under the active GOOS/CGO
	// (e.g., Linux cgo files when checking on macOS) so import/cgo/linkname rules hold cross-OS (TOB-37).
	crossViolations, err := checkUnloadedPlatformGoFiles(opts.Dir, opts.ModulePath, loadedFiles)
	if err != nil {
		return nil, err
	}
	violations = append(violations, crossViolations...)

	sort.Slice(violations, func(i, j int) bool {
		if violations[i].Rule != violations[j].Rule {
			return violations[i].Rule < violations[j].Rule
		}
		if violations[i].Package != violations[j].Package {
			return violations[i].Package < violations[j].Package
		}
		if violations[i].Position != violations[j].Position {
			return violations[i].Position < violations[j].Position
		}
		return violations[i].Detail < violations[j].Detail
	})
	return violations, nil
}

func checkNoAssemblyFiles(root string) ([]Violation, error) {
	var out []Violation
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rErr := filepath.Rel(root, path)
		if rErr != nil {
			rel = path
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			name := d.Name()
			if (relSlash != "." && strings.HasPrefix(name, ".")) || name == "node_modules" || name == "testdata" ||
				relSlash == "build" || relSlash == "frontend/dist" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := filepath.Ext(d.Name())
		if ext == ".s" || ext == ".S" || ext == ".syso" {
			out = append(out, Violation{
				Rule:     "no-assembly",
				Package:  filepath.ToSlash(filepath.Dir(rel)),
				Position: relSlash,
				Detail:   "assembly and prebuilt object files (.s/.S/.syso) are prohibited",
			})
		}
		return nil
	})
	return out, err
}

// Native C/ObjC/Swift APIs forbidden outside Go's egress and helperhost boundaries (TOB-37,
// VHA-027): URL loading, Network.framework (NWConnection, nw_connection_*), CoreFoundation
// streams and sockets, Foundation host streams, DNS lookups, internet address families
// (AF_ and PF_), and every way to start a process or load code at run time.
var (
	forbiddenNativeAlwaysRe = regexp.MustCompile(`\b(` +
		`NSURLSession|NSURLConnection|URLSession|CFNetwork|CFHTTP\w*|` +
		`GSocketClient|GSocketConnection|g_socket_client_\w+|g_socket_new\w*|g_resolver_\w+|SoupSession|soup_session_\w+|` +
		`NWConnection\w*|NWListener|NWEndpoint|NWBrowser|NWParameters|NWProtocol\w*|nw_(?:connection|listener|endpoint|browser|parameters|establishment_report|protocol)_\w+|` +
		`CFStream\w*|CFSocket\w*|CFReadStreamCreate\w*|CFWriteStreamCreate\w*|getStreamsToHost\w*|streamTaskWithHostName|NSSocketPort|NSNetService\w*|` +
		`getaddrinfo|gethostbyname\w*|gethostbyaddr|res_n?query|res_n?search|DNSService\w+|` +
		`AF_INET6?|PF_INET6?|` +
		`NSTask|NSUserUnixTask|NSUserScriptTask|NSUserAppleScriptTask|NSAppleScript|OSAScript|` +
		`posix_spawnp?|popen|system|fork|vfork|forkpty|syscall|execv\w*|execl\w*|dlopen|dlsym|NSCreateObjectFileImageFromMemory` +
		`)\b`)
	// forbiddenNativeCallRe requires call syntax for C functions whose names are common
	// words, so "system" or "fork" in prose or a type does not match.
	forbiddenNativeCallRe   = regexp.MustCompile(`\b(posix_spawnp?|popen|system|fork|vfork|forkpty|syscall|execv\w*|execl\w*|dlopen|dlsym)\s*\(`)
	forbiddenNativeSocketRe = regexp.MustCompile(`\b(socket|connect)\s*\(`)
	// forbiddenSwiftProcessRe matches Foundation's Process in Swift: Process(), Process.run,
	// or Foundation.Process.
	forbiddenSwiftProcessRe = regexp.MustCompile(`\bProcess\s*(?:\(|\.run\b|\.launchedProcess\b)|\bFoundation\.Process\b`)
)

// nativeCallOnly are the forbiddenNativeAlwaysRe names that count only in call syntax.
var nativeCallOnly = regexp.MustCompile(`^(posix_spawnp?|popen|system|fork|vfork|forkpty|syscall|execv\w*|execl\w*|dlopen|dlsym)$`)

// forbiddenNativeLaunchRe matches APIs that open a URL or start another app: they reach
// the network or a process through that app. Only the shells that open the person's
// browser, and the helper host launcher, may use them.
var forbiddenNativeLaunchRe = regexp.MustCompile(`\b(NSWorkspace\w*|LSOpen\w*|openApplicationAtURL|g_app_info_launch\w*|g_desktop_app_info_launch\w*|g_spawn_\w+|g_subprocess_\w+|GSubprocess\w*|gtk_show_uri\w*)\b`)

var allowedNativeLaunchFiles = map[string]bool{
	"cmd/desktop/shell_darwin.m":      true,
	"cmd/desktop/helperhost_darwin.m": true,
	"cmd/desktop/shell_linux.c":       true,
}

// forbiddenNativeURLReadRe matches Foundation readers that load a URL, which may be a
// network URL. The document picker reads the file the person chose with one.
var forbiddenNativeURLReadRe = regexp.MustCompile(`\b\w+WithContentsOfURL\b`)

var allowedNativeURLReadFiles = map[string]bool{
	"cmd/desktop/shell_darwin.m": true,
}

// nativeSourceExts are the C, C++, Objective-C and Swift files that checkNativeSources reads.
var nativeSourceExts = map[string]bool{
	".c": true, ".cc": true, ".cpp": true, ".cxx": true, ".m": true, ".mm": true,
	".h": true, ".hh": true, ".hpp": true, ".hxx": true, ".inl": true, ".ipp": true, ".swift": true,
}

// Native files explicitly allowed to open local AF_UNIX sockets (AF_INET/AF_INET6 stay forbidden).
var allowedNativeUnixSocketFiles = map[string]bool{
	"cmd/desktop/helperhost_darwin.m": true,
}

func checkNativeSources(root string) ([]Violation, error) {
	var out []Violation
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rErr := filepath.Rel(root, path)
		if rErr != nil {
			rel = path
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			name := d.Name()
			if (relSlash != "." && strings.HasPrefix(name, ".")) || name == "node_modules" || name == "testdata" ||
				relSlash == "build" || relSlash == "frontend/dist" || relSlash == "internal/third_party" {
				return filepath.SkipDir
			}
			return nil
		}
		ext := strings.ToLower(filepath.Ext(d.Name()))
		if ext == ".go" && !strings.HasSuffix(d.Name(), "_test.go") {
			// The cgo preamble above import "C" is C code compiled into the app (VHA-027).
			vs, err := checkCgoPreamble(path, relSlash)
			out = append(out, vs...)
			return err
		}
		if !nativeSourceExts[ext] {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		out = append(out, scanNativeText(stripNativeComments(string(raw)), relSlash, 1, ext == ".swift")...)
		return nil
	})
	return out, err
}

// checkCgoPreamble scans the cgo preamble of a Go file that imports "C", the comment
// right above the import, with the rules of native files.
func checkCgoPreamble(file, relSlash string) ([]Violation, error) {
	src, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	if !bytes.Contains(src, []byte(`"C"`)) {
		return nil, nil
	}
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, src, parser.ImportsOnly|parser.ParseComments)
	if err != nil {
		return nil, nil // the package load reports a file that does not parse
	}
	var out []Violation
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.IMPORT {
			continue
		}
		for _, spec := range gd.Specs {
			is, ok := spec.(*ast.ImportSpec)
			if !ok || is.Path.Value != `"C"` {
				continue
			}
			doc := is.Doc
			if doc == nil && len(gd.Specs) == 1 {
				doc = gd.Doc
			}
			if doc == nil {
				continue
			}
			for _, c := range doc.List {
				text := c.Text
				if strings.HasPrefix(text, "//") {
					text = text[2:]
				} else {
					text = strings.TrimSuffix(strings.TrimPrefix(text, "/*"), "*/")
				}
				line := fset.Position(c.Pos()).Line
				out = append(out, scanNativeText(stripNativeComments(text), relSlash, line, false)...)
			}
		}
	}
	return out, nil
}

// scanNativeText applies the native capability rules to C, Objective-C or Swift text
// whose comments are already removed; firstLine is the file line of its first line.
func scanNativeText(text, relSlash string, firstLine int, swift bool) []Violation {
	var out []Violation
	pkg := path.Dir(relSlash)
	add := func(lineNo int, detail string) {
		out = append(out, Violation{
			Rule:     "native-capability",
			Package:  pkg,
			Position: fmt.Sprintf("%s:%d", relSlash, lineNo),
			Detail:   detail,
		})
	}
	for idx, line := range strings.Split(text, "\n") {
		lineNo := firstLine + idx
		for _, m := range forbiddenNativeAlwaysRe.FindAllString(line, -1) {
			// Require call syntax for C functions so identifiers such as "system" in prose/types don't match.
			if nativeCallOnly.MatchString(m) && !slices.ContainsFunc(forbiddenNativeCallRe.FindAllStringSubmatch(line, -1), func(c []string) bool { return c[1] == m }) {
				continue
			}
			add(lineNo, fmt.Sprintf("forbidden native network/exec symbol %q", m))
		}
		if swift {
			if m := forbiddenSwiftProcessRe.FindString(line); m != "" {
				add(lineNo, fmt.Sprintf("forbidden native process launch %q", strings.TrimSpace(m)))
			}
		}
		if !allowedNativeUnixSocketFiles[relSlash] {
			if m := forbiddenNativeSocketRe.FindStringSubmatch(line); len(m) > 1 {
				add(lineNo, fmt.Sprintf("forbidden native socket call %q", m[1]))
			}
		}
		if !allowedNativeLaunchFiles[relSlash] {
			if m := forbiddenNativeLaunchRe.FindString(line); m != "" {
				add(lineNo, fmt.Sprintf("forbidden native app launch %q outside the shells that open the browser", m))
			}
		}
		if !allowedNativeURLReadFiles[relSlash] {
			if m := forbiddenNativeURLReadRe.FindString(line); m != "" {
				add(lineNo, fmt.Sprintf("forbidden native URL read %q", m))
			}
		}
	}
	return out
}

// stripNativeComments removes // and /* */ comments while preserving newlines and respecting strings.
func stripNativeComments(src string) string {
	var b strings.Builder
	b.Grow(len(src))
	for i := 0; i < len(src); {
		switch {
		case src[i] == '"' || src[i] == '\'':
			q := src[i]
			b.WriteByte(q)
			i++
			for i < len(src) {
				c := src[i]
				b.WriteByte(c)
				i++
				if c == '\\' && i < len(src) {
					b.WriteByte(src[i])
					i++
					continue
				}
				if c == q {
					break
				}
			}
		case i+1 < len(src) && src[i] == '/' && src[i+1] == '/':
			i += 2
			for i < len(src) && src[i] != '\n' {
				i++
			}
		case i+1 < len(src) && src[i] == '/' && src[i+1] == '*':
			i += 2
			for i+1 < len(src) && !(src[i] == '*' && src[i+1] == '/') {
				if src[i] == '\n' {
					b.WriteByte('\n')
				}
				i++
			}
			if i+1 < len(src) {
				i += 2
			}
		default:
			b.WriteByte(src[i])
			i++
		}
	}
	return b.String()
}

func checkImports(rel, modulePath string, fset *token.FileSet, seenImports map[string]token.Pos, usesCgo bool) []Violation {
	var out []Violation

	// Rule: cgo-allowlist.
	if usesCgo && !cgoAllowedPackages[rel] {
		out = append(out, Violation{
			Rule:    "cgo-allowlist",
			Package: rel,
			Detail:  `cgo (import "C") is permitted only in cmd/desktop, cmd/helperhost, cmd/mobile and internal/secrets`,
		})
	}

	// Rules on direct imports: package-dag, no-process-exec, no-third-party-net, no-net-rpc.
	for impPath, pos := range seenImports {
		posStr := formatPos(fset, pos)

		if impPath == "C" || impPath == "runtime/cgo" {
			continue
		}
		if impPath == "os/exec" {
			if !processExecAllowedPackages[rel] {
				out = append(out, Violation{
					Rule:     "no-process-exec",
					Package:  rel,
					Position: posStr,
					Detail:   `importing "os/exec" is prohibited in production packages other than cmd/helperhost`,
				})
			}
			continue
		}
		if rel == "internal/chain/sim" && impPath == "net/http" {
			out = append(out, Violation{
				Rule:     "outbound-network",
				Package:  rel,
				Position: posStr,
				Detail:   `importing "net/http" directly is prohibited in internal/chain/sim`,
			})
			continue
		}
		if impPath == "plugin" {
			// A Go plugin loads and runs code at run time that the checks above never saw.
			out = append(out, Violation{
				Rule:     "no-process-exec",
				Package:  rel,
				Position: posStr,
				Detail:   `importing "plugin" is prohibited: it loads code at run time`,
			})
			continue
		}
		if impPath == "net/rpc" || impPath == "net/rpc/jsonrpc" {
			if rel != "internal/egress" {
				out = append(out, Violation{
					Rule:     "outbound-network",
					Package:  rel,
					Position: posStr,
					Detail:   fmt.Sprintf("importing %q is prohibited outside internal/egress", impPath),
				})
			}
			continue
		}

		// Internal module imports -> enforce strict DAG.
		if impPath == modulePath || strings.HasPrefix(impPath, modulePath+"/") {
			impRel := relPkgPath(impPath, modulePath)
			if impRel == "internal/archtest" {
				out = append(out, Violation{
					Rule:     "package-dag",
					Package:  rel,
					Position: posStr,
					Detail:   "production packages cannot import internal/archtest",
				})
				continue
			}
			if isObservePackage(impRel) && !mayImportObserve(rel) {
				out = append(out, Violation{
					Rule:     "observe-offline",
					Package:  rel,
					Position: posStr,
					Detail:   fmt.Sprintf("%q is offline-only: only internal/observe/... and cmd/inspect may import it", impRel),
				})
				continue
			}
			if !isAllowedInternalImport(rel, impRel) {
				out = append(out, Violation{
					Rule:     "package-dag",
					Package:  rel,
					Position: posStr,
					Detail:   fmt.Sprintf("forbidden internal import %q from %q", impRel, rel),
				})
			}
			continue
		}

		// Non-stdlib third-party imports (contains a domain dot in first path segment).
		if isThirdPartyImport(impPath) {
			if matchesAnyPrefix(impPath, forbiddenThirdPartyNetPrefixes) {
				out = append(out, Violation{
					Rule:     "no-third-party-net",
					Package:  rel,
					Position: posStr,
					Detail:   fmt.Sprintf("forbidden third-party network wrapper %q", impPath),
				})
				continue
			}
			// DA-13 uses the pinned go-ethereum RLP encoder for block body verification.
			allowedRLP := rel == "internal/chain/query" && impPath == "github.com/ethereum/go-ethereum/rlp"
			// The document reader runs LiteParse as WebAssembly with no file system or
			// network (docs/design/document-ingestion.md). Only internal/docread loads it.
			allowedReader := rel == "internal/docread" && matchesAnyPrefix(impPath, documentReaderPrefixes)
			if !allowedRLP && !allowedReader && !matchesAnyPrefix(impPath, allowedThirdPartyPrefixes) {
				out = append(out, Violation{
					Rule:     "no-third-party-net",
					Package:  rel,
					Position: posStr,
					Detail:   fmt.Sprintf("unapproved third-party dependency %q (not in DA-00..DA-20 allow-list)", impPath),
				})
			}
		}
	}

	return out
}

// checkUnloadedPlatformGoFiles inspects production platform-specific Go source files that
// were skipped under the active GOOS/CGO (for example, Linux cgo files when running on macOS).
func checkUnloadedPlatformGoFiles(root, modulePath string, loadedFiles map[string]bool) ([]Violation, error) {
	var out []Violation
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, rErr := filepath.Rel(root, path)
		if rErr != nil {
			rel = path
		}
		relSlash := filepath.ToSlash(rel)
		if d.IsDir() {
			name := d.Name()
			if name == ".git" || name == "node_modules" || name == "testdata" ||
				relSlash == "build" || relSlash == "frontend/dist" ||
				relSlash == "internal/third_party" || relSlash == "internal/archtest" {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		if loadedFiles[filepath.Clean(path)] {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		expr, hasExpr := fileBuildConstraint(string(raw))
		if !isProductionPlatformFile(expr, hasExpr) {
			return nil
		}
		pkgRel := filepath.ToSlash(filepath.Dir(rel))
		fset := token.NewFileSet()
		f, err := parser.ParseFile(fset, path, raw, 0)
		if err != nil {
			return err
		}
		seenImports := make(map[string]token.Pos, len(f.Imports))
		localImports := make(map[string]string, len(f.Imports))
		usesCgo := false
		for _, imp := range f.Imports {
			impPath := strings.Trim(imp.Path.Value, `"`)
			if impPath == "C" || impPath == "runtime/cgo" {
				usesCgo = true
			}
			if _, ok := seenImports[impPath]; !ok {
				seenImports[impPath] = imp.Pos()
			}
			var localName string
			if imp.Name != nil {
				localName = imp.Name.Name
			} else {
				localName = filepath.Base(impPath)
			}
			if localName != "" && localName != "_" && localName != "." {
				localImports[localName] = impPath
			}
		}
		out = append(out, checkImports(pkgRel, modulePath, fset, seenImports, usesCgo)...)
		out = append(out, checkNoLinknameFile(path, pkgRel)...)
		out = append(out, checkASTSymbols(f, fset, pkgRel, modulePath, localImports)...)
		return nil
	})
	return out, err
}

// checkASTSymbols enforces outbound-network, listener-restriction, no-process-exec, and
// execution-store symbol rules on unloaded cross-platform Go files using AST selector lookup.
func checkASTSymbols(f *ast.File, fset *token.FileSet, rel, modulePath string, localImports map[string]string) []Violation {
	var out []Violation
	_, listenerAllowed := allowedFixedListeners[rel]
	ast.Inspect(f, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		ident, ok := sel.X.(*ast.Ident)
		if !ok {
			return true
		}
		impPath, ok := localImports[ident.Name]
		if !ok {
			return true
		}
		sym := sel.Sel.Name
		posStr := formatPos(fset, sel.Pos())
		if impPath == modulePath+"/internal/store" && sym == "ExecutionDB" && rel != "internal/store/executionstore" {
			out = append(out, Violation{
				Rule:     "execution-store",
				Package:  rel,
				Position: posStr,
				Detail:   "only the SQLite execution adapter may access the execution database",
			})
		}
		helperHostDialer := rel == helperHostPackage && impPath == "net" && sym == "Dialer"
		if rel != "internal/egress" && !helperHostDialer {
			if syms, ok := forbiddenOutboundSyms[impPath]; ok && syms[sym] {
				out = append(out, Violation{
					Rule:     "outbound-network",
					Package:  rel,
					Position: posStr,
					Detail:   fmt.Sprintf("forbidden outbound network/DNS reference %s.%s outside internal/egress", impPath, sym),
				})
			}
		}
		if !listenerAllowed && rel != helperHostPackage && !pickedPortSym(rel, impPath, sym) {
			if syms, ok := forbiddenListenSyms[impPath]; ok && syms[sym] {
				out = append(out, Violation{
					Rule:     "listener-restriction",
					Package:  rel,
					Position: posStr,
					Detail:   fmt.Sprintf("forbidden network listener %s.%s outside allowed loopback listener packages", impPath, sym),
				})
			}
		}
		if syms, ok := forbiddenExecSyms[impPath]; ok && syms[sym] {
			out = append(out, Violation{
				Rule:     "no-process-exec",
				Package:  rel,
				Position: posStr,
				Detail:   fmt.Sprintf("forbidden raw process/socket/syscall symbol %s.%s", impPath, sym),
			})
		}
		return true
	})
	return out
}

func fileBuildConstraint(src string) (constraint.Expr, bool) {
	scanner := bufio.NewScanner(strings.NewReader(src))
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "package ") {
			break
		}
		if constraint.IsGoBuild(line) {
			if expr, err := constraint.Parse(line); err == nil {
				return expr, true
			}
		}
	}
	return nil, false
}

// isProductionPlatformFile reports whether a skipped Go file targets a production OS
// (darwin, linux, windows) without requiring non-shipping dev/gate/live build tags.
func isProductionPlatformFile(expr constraint.Expr, hasExpr bool) bool {
	if !hasExpr || expr == nil {
		return true
	}
	for _, goos := range []string{"darwin", "linux", "windows"} {
		if expr.Eval(func(tag string) bool {
			return tag == goos || tag == "amd64" || tag == "arm64" || tag == "cgo" || tag == "unix" || tag == "purego" || tag == "speechanalyzer"
		}) {
			return true
		}
	}
	return false
}

func checkPackage(pkg *packages.Package, rel, modulePath string) []Violation {
	var out []Violation

	// Collect both declared imports (from GoFiles AST, which catches import "C" before cgo rewriting)
	// and resolved pkg.Imports.
	seenImports := make(map[string]token.Pos)
	usesCgo := false

	for _, f := range pkg.Syntax {
		for _, imp := range f.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			if path == "C" {
				usesCgo = true
			}
			if _, ok := seenImports[path]; !ok {
				seenImports[path] = imp.Pos()
			}
		}
	}
	for path := range pkg.Imports {
		if path == "C" || path == "runtime/cgo" {
			usesCgo = true
		}
		if _, ok := seenImports[path]; !ok {
			seenImports[path] = token.NoPos
		}
	}

	out = append(out, checkImports(rel, modulePath, pkg.Fset, seenImports, usesCgo)...)

	// Rule: no-linkname (inspect raw Go source files to catch even non-doc directives).
	for _, goFile := range pkg.GoFiles {
		out = append(out, checkNoLinknameFile(goFile, rel)...)
	}

	// Build exact set of real repository Go source files for this package so that
	// only compiler-generated cgo bridge files outside pkg.GoFiles are skipped.
	realGoFiles := make(map[string]bool, len(pkg.GoFiles))
	for _, gf := range pkg.GoFiles {
		realGoFiles[filepath.Clean(gf)] = true
	}

	// Type-aware symbol checks across TypesInfo.Uses.
	if pkg.TypesInfo != nil {
		expectedListenAddr, listenerAllowed := allowedFixedListeners[rel]
		for id, obj := range pkg.TypesInfo.Uses {
			if obj == nil || obj.Pkg() == nil || !isPackageLevelObject(obj) {
				continue
			}
			// Ignore references emitted inside generated cgo files that are not real GoFiles.
			pos := pkg.Fset.Position(id.Pos())
			if pos.Filename != "" && !realGoFiles[filepath.Clean(pos.Filename)] && isCgoGeneratedFile(pos.Filename) {
				continue
			}
			objPkg := obj.Pkg().Path()
			objName := obj.Name()

			if objPkg == modulePath+"/internal/store" && objName == "ExecutionDB" && rel != "internal/store/executionstore" {
				out = append(out, Violation{
					Rule: "execution-store", Package: rel,
					Position: formatPos(pkg.Fset, id.Pos()),
					Detail:   "only the SQLite execution adapter may access the execution database",
				})
			}

			helperHostDialer := rel == helperHostPackage && objPkg == "net" && objName == "Dialer"
			if rel != "internal/egress" && !helperHostDialer {
				if syms, ok := forbiddenOutboundSyms[objPkg]; ok && syms[objName] {
					out = append(out, Violation{
						Rule:     "outbound-network",
						Package:  rel,
						Position: formatPos(pkg.Fset, id.Pos()),
						Detail:   fmt.Sprintf("forbidden outbound network/DNS reference %s.%s outside internal/egress", objPkg, objName),
					})
				}
			}

			helperHostListen := rel == helperHostPackage && objPkg == "net" && objName == "Listen"
			if !listenerAllowed && !helperHostListen && !pickedPortSym(rel, objPkg, objName) {
				if syms, ok := forbiddenListenSyms[objPkg]; ok && syms[objName] {
					out = append(out, Violation{
						Rule:     "listener-restriction",
						Package:  rel,
						Position: formatPos(pkg.Fset, id.Pos()),
						Detail:   fmt.Sprintf("forbidden listener reference %s.%s outside allowed fixed-loopback listener packages", objPkg, objName),
					})
				}
			}

			if syms, ok := forbiddenExecSyms[objPkg]; ok && syms[objName] {
				out = append(out, Violation{
					Rule:     "no-process-exec",
					Package:  rel,
					Position: formatPos(pkg.Fset, id.Pos()),
					Detail:   fmt.Sprintf("forbidden process-exec reference %s.%s", objPkg, objName),
				})
			}
		}

		// Inside allowed fixed-loopback listener packages, every listener call MUST bind strictly
		// to its exact constant loopback address.
		if listenerAllowed {
			out = append(out, checkFixedListenerCalls(pkg, rel, expectedListenAddr)...)
		}
		if pickedPortListeners[rel] {
			out = append(out, checkPickedPortListeners(pkg, rel)...)
		}
		if rel == helperHostPackage {
			out = append(out, checkHelperHostListeners(pkg, rel)...)
			out = append(out, checkHelperHostDials(pkg, rel)...)
		}
	}

	return out
}

// checkPickedPortListeners enforces that every net.Listen in a picked-port helper is a
// direct call with constant "tcp" on net.JoinHostPort with constant host "127.0.0.1".
func checkPickedPortListeners(pkg *packages.Package, rel string) []Violation {
	info := pkg.TypesInfo
	var out []Violation
	directCallees := make(map[*ast.Ident]bool)
	for _, f := range pkg.Syntax {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			id := nameIdent(call.Fun)
			if id == nil || !isPkgFunc(info.Uses[id], "net", "Listen") {
				return true
			}
			directCallees[id] = true
			var netVal, host string
			var okNet, okHost bool
			if len(call.Args) == 2 {
				netVal, okNet = constStringArg(info, call.Args[0])
				host, okHost = joinHostPortHost(info, call.Args[1])
			}
			if !okNet || netVal != "tcp" || !okHost || host != "127.0.0.1" {
				out = append(out, Violation{
					Rule:     "listener-restriction",
					Package:  rel,
					Position: formatPos(pkg.Fset, call.Pos()),
					Detail:   fmt.Sprintf(`%s net.Listen must use constant "tcp" on net.JoinHostPort with constant host "127.0.0.1" (got net=%q const=%v, host=%q const=%v)`, rel, netVal, okNet, host, okHost),
				})
			}
			return true
		})
	}
	for id, obj := range info.Uses {
		if isPkgFunc(obj, "net", "Listen") && !directCallees[id] {
			out = append(out, Violation{
				Rule:     "listener-restriction",
				Package:  rel,
				Position: formatPos(pkg.Fset, id.Pos()),
				Detail:   fmt.Sprintf("indirect reference to net.Listen is prohibited in %s", rel),
			})
		}
	}
	return out
}

// checkHelperHostListeners enforces helperhost-listener: every net.Listen in the helper
// host is a direct call with constant "unix" (the lease socket, whose path depends on the
// home folder) or constant "tcp" on constant "127.0.0.1:0" (a free-port pick).
func checkHelperHostListeners(pkg *packages.Package, rel string) []Violation {
	info := pkg.TypesInfo
	var out []Violation
	directCallees := make(map[*ast.Ident]bool)
	for _, f := range pkg.Syntax {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			id := nameIdent(call.Fun)
			if id == nil || !isPkgFunc(info.Uses[id], "net", "Listen") {
				return true
			}
			directCallees[id] = true
			var netVal, addrVal string
			var okNet, okAddr bool
			if len(call.Args) == 2 {
				netVal, okNet = constStringArg(info, call.Args[0])
				addrVal, okAddr = constStringArg(info, call.Args[1])
			}
			unix := okNet && netVal == "unix"
			freePort := okNet && netVal == "tcp" && okAddr && addrVal == "127.0.0.1:0"
			if !unix && !freePort {
				out = append(out, Violation{
					Rule:     "helperhost-listener",
					Package:  rel,
					Position: formatPos(pkg.Fset, call.Pos()),
					Detail:   fmt.Sprintf(`%s net.Listen must use constant "unix", or constant "tcp" with constant "127.0.0.1:0" (got net=%q const=%v, addr=%q const=%v)`, rel, netVal, okNet, addrVal, okAddr),
				})
			}
			return true
		})
	}
	for id, obj := range info.Uses {
		if isPkgFunc(obj, "net", "Listen") && !directCallees[id] {
			out = append(out, Violation{
				Rule:     "helperhost-listener",
				Package:  rel,
				Position: formatPos(pkg.Fset, id.Pos()),
				Detail:   fmt.Sprintf("indirect reference to net.Listen is prohibited in %s", rel),
			})
		}
	}
	return out
}

// checkHelperHostDials enforces helperhost-loopback-dial: the helper host dials only with
// (&net.Dialer{...}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", port)).
// net.Dialer may be named only as the receiver literal of that call, so no Dialer value
// can reach an interface, a method value or another Dial method.
func checkHelperHostDials(pkg *packages.Package, rel string) []Violation {
	info := pkg.TypesInfo
	var out []Violation
	report := func(pos token.Pos, detail string) {
		out = append(out, Violation{
			Rule:     "helperhost-loopback-dial",
			Package:  rel,
			Position: formatPos(pkg.Fset, pos),
			Detail:   detail,
		})
	}
	directSelectors := make(map[*ast.SelectorExpr]bool)
	receiverLiteralTypes := make(map[*ast.Ident]bool)
	for _, f := range pkg.Syntax {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
			if !ok {
				return true
			}
			selection, ok := info.Selections[sel]
			if !ok || !isDialerMethod(selection.Obj()) {
				return true
			}
			directSelectors[sel] = true
			if name := selection.Obj().Name(); name != "DialContext" {
				report(call.Pos(), fmt.Sprintf("%s may call only net.Dialer.DialContext, not %s", rel, name))
				return true
			}
			typeID := dialerLiteralType(info, sel.X)
			if typeID == nil {
				report(call.Pos(), fmt.Sprintf("%s DialContext receiver must be a &net.Dialer{...} literal", rel))
				return true
			}
			receiverLiteralTypes[typeID] = true
			var netVal, host string
			var okNet, okHost bool
			if len(call.Args) == 3 {
				netVal, okNet = constStringArg(info, call.Args[1])
				host, okHost = joinHostPortHost(info, call.Args[2])
			}
			if !okNet || netVal != "tcp" || !okHost || host != "127.0.0.1" {
				report(call.Pos(), fmt.Sprintf(`%s DialContext must dial constant "tcp" to net.JoinHostPort with constant host "127.0.0.1" (got net=%q const=%v, host=%q const=%v)`, rel, netVal, okNet, host, okHost))
			}
			return true
		})
	}
	for sel, selection := range info.Selections {
		if isDialerMethod(selection.Obj()) && !directSelectors[sel] {
			report(sel.Pos(), fmt.Sprintf("%s must call net.Dialer.%s directly, not use it as a value", rel, selection.Obj().Name()))
		}
	}
	for id, obj := range info.Uses {
		if isNetDialerType(obj) && !receiverLiteralTypes[id] {
			report(id.Pos(), fmt.Sprintf("%s may name net.Dialer only as the &net.Dialer{...} receiver of a direct DialContext call", rel))
		}
	}
	return out
}

// dialerLiteralType returns the type identifier of x when x is &net.Dialer{...}.
func dialerLiteralType(info *types.Info, x ast.Expr) *ast.Ident {
	x = ast.Unparen(x)
	if u, ok := x.(*ast.UnaryExpr); ok && u.Op == token.AND {
		x = ast.Unparen(u.X)
	}
	lit, ok := x.(*ast.CompositeLit)
	if !ok {
		return nil
	}
	id := nameIdent(lit.Type)
	if id == nil || !isNetDialerType(info.Uses[id]) {
		return nil
	}
	return id
}

// joinHostPortHost returns the constant host of a direct net.JoinHostPort(host, port) call.
func joinHostPortHost(info *types.Info, expr ast.Expr) (string, bool) {
	call, ok := ast.Unparen(expr).(*ast.CallExpr)
	if !ok || len(call.Args) != 2 {
		return "", false
	}
	id := nameIdent(call.Fun)
	if id == nil || !isPkgFunc(info.Uses[id], "net", "JoinHostPort") {
		return "", false
	}
	return constStringArg(info, call.Args[0])
}

// nameIdent returns the identifier that names e: x for x, and Sel for pkg.Sel.
func nameIdent(e ast.Expr) *ast.Ident {
	switch e := ast.Unparen(e).(type) {
	case *ast.Ident:
		return e
	case *ast.SelectorExpr:
		return e.Sel
	}
	return nil
}

func isPkgFunc(obj types.Object, pkgPath, name string) bool {
	fn, ok := obj.(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == pkgPath && fn.Name() == name && isPackageLevelObject(fn)
}

func isNetDialerType(obj types.Object) bool {
	tn, ok := obj.(*types.TypeName)
	return ok && tn.Pkg() != nil && tn.Pkg().Path() == "net" && tn.Name() == "Dialer"
}

func isDialerMethod(obj types.Object) bool {
	fn, ok := obj.(*types.Func)
	if !ok {
		return false
	}
	recv := fn.Type().(*types.Signature).Recv()
	if recv == nil {
		return false
	}
	t := recv.Type()
	if p, ok := t.(*types.Pointer); ok {
		t = p.Elem()
	}
	named, ok := t.(*types.Named)
	return ok && isNetDialerType(named.Obj())
}

func checkNoLinknameFile(path, rel string) []Violation {
	f, err := os.Open(path)
	if err != nil {
		return []Violation{{
			Rule:     "no-linkname",
			Package:  rel,
			Position: filepath.Base(path),
			Detail:   fmt.Sprintf("failed to open Go source file for //go:linkname inspection: %v", err),
		}}
	}
	defer f.Close()

	var out []Violation
	reader := bufio.NewReader(f)
	lineNo := 0
	for {
		line, rErr := reader.ReadString('\n')
		if len(line) > 0 {
			lineNo++
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "//go:linkname") {
				out = append(out, Violation{
					Rule:     "no-linkname",
					Package:  rel,
					Position: fmt.Sprintf("%s:%d", filepath.Base(path), lineNo),
					Detail:   "//go:linkname directive is prohibited in production packages",
				})
			}
		}
		if rErr != nil {
			if rErr != io.EOF {
				out = append(out, Violation{
					Rule:     "no-linkname",
					Package:  rel,
					Position: fmt.Sprintf("%s:%d", filepath.Base(path), lineNo),
					Detail:   fmt.Sprintf("failed to read Go source file for //go:linkname inspection: %v", rErr),
				})
			}
			break
		}
	}
	return out
}

func checkFixedListenerCalls(pkg *packages.Package, rel, expectedAddr string) []Violation {
	var out []Violation
	verifiedDirectListenCalls := 0
	for _, f := range pkg.Syntax {
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			fn := calledFunc(pkg.TypesInfo, call.Fun)
			if fn == nil || fn.Pkg() == nil {
				return true
			}
			if fn.Pkg().Path() == "net" && fn.Name() == "Listen" && isPackageLevelObject(fn) {
				verifiedDirectListenCalls++
				if len(call.Args) != 2 {
					out = append(out, Violation{
						Rule:     "listener-restriction",
						Package:  rel,
						Position: formatPos(pkg.Fset, call.Pos()),
						Detail:   "unexpected net.Listen argument count",
					})
					return true
				}
				netVal, okNet := constStringArg(pkg.TypesInfo, call.Args[0])
				addrVal, okAddr := constStringArg(pkg.TypesInfo, call.Args[1])
				if !okNet || (netVal != "tcp" && netVal != "tcp4") || !okAddr || addrVal != expectedAddr {
					out = append(out, Violation{
						Rule:     "listener-restriction",
						Package:  rel,
						Position: formatPos(pkg.Fset, call.Pos()),
						Detail:   fmt.Sprintf("%s net.Listen must bind constant tcp %q (got net=%q const=%v, addr=%q const=%v)", rel, expectedAddr, netVal, okNet, addrVal, okAddr),
					})
				}
			}
			return true
		})
	}
	// Check ALL listener references (both direct calls and function/method values) in Uses and Selections.
	totalListenRefs := 0
	for id, obj := range pkg.TypesInfo.Uses {
		if obj == nil || obj.Pkg() == nil {
			continue
		}
		objPkg := obj.Pkg().Path()
		objName := obj.Name()
		if isPackageLevelObject(obj) {
			if objPkg == "net" && objName == "Listen" {
				totalListenRefs++
				continue
			}
			if (objPkg == "net" && (objName == "ListenConfig" || objName == "ListenTCP" || objName == "ListenUDP" || objName == "ListenIP" || objName == "ListenUnix" || objName == "ListenUnixgram" || objName == "ListenPacket" || objName == "FileListener" || objName == "FilePacketConn")) ||
				(objPkg == "crypto/tls" && (objName == "Listen" || objName == "NewListener")) ||
				(objPkg == "net/http" && (objName == "ListenAndServe" || objName == "ListenAndServeTLS" || objName == "Serve" || objName == "ServeTLS")) {
				out = append(out, Violation{
					Rule:     "listener-restriction",
					Package:  rel,
					Position: formatPos(pkg.Fset, id.Pos()),
					Detail:   fmt.Sprintf("%s must bind only via net.Listen(\"tcp\", %q), not %s.%s", rel, expectedAddr, objPkg, objName),
				})
			}
		} else if fn, ok := obj.(*types.Func); ok {
			if objPkg == "net/http" && (objName == "ListenAndServe" || objName == "ListenAndServeTLS") {
				out = append(out, Violation{
					Rule:     "listener-restriction",
					Package:  rel,
					Position: formatPos(pkg.Fset, id.Pos()),
					Detail:   fmt.Sprintf("%s must bind only via net.Listen(\"tcp\", %q), not method %s", rel, expectedAddr, fn.FullName()),
				})
			}
		}
	}
	for selExpr, sel := range pkg.TypesInfo.Selections {
		fn, ok := sel.Obj().(*types.Func)
		if !ok || fn.Pkg() == nil {
			continue
		}
		if fn.Pkg().Path() == "net/http" && (fn.Name() == "ListenAndServe" || fn.Name() == "ListenAndServeTLS") {
			out = append(out, Violation{
				Rule:     "listener-restriction",
				Package:  rel,
				Position: formatPos(pkg.Fset, selExpr.Pos()),
				Detail:   fmt.Sprintf("%s must bind only via net.Listen(\"tcp\", %q), not method %s", rel, expectedAddr, fn.FullName()),
			})
		}
	}
	if totalListenRefs > verifiedDirectListenCalls {
		out = append(out, Violation{
			Rule:    "listener-restriction",
			Package: rel,
			Detail:  fmt.Sprintf("indirect reference to net.Listen is prohibited in %s", rel),
		})
	}
	return out
}

func calledFunc(info *types.Info, fun ast.Expr) *types.Func {
	switch e := fun.(type) {
	case *ast.Ident:
		if fn, ok := info.Uses[e].(*types.Func); ok {
			return fn
		}
	case *ast.SelectorExpr:
		if sel, ok := info.Selections[e]; ok {
			if fn, ok := sel.Obj().(*types.Func); ok {
				return fn
			}
		}
		if fn, ok := info.Uses[e.Sel].(*types.Func); ok {
			return fn
		}
	}
	return nil
}

func constStringArg(info *types.Info, expr ast.Expr) (string, bool) {
	tv, ok := info.Types[expr]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(tv.Value), true
}

func isAllowedInternalImport(fromRel, toRel string) bool {
	if fromRel == "cmd/desktop" {
		// Entrypoint composes all internal packages.
		return true
	}
	if strings.HasPrefix(fromRel, "internal/model/") {
		return toRel == "internal/egress" || toRel == "internal/core" || toRel == "internal/model"
	}
	allowed, ok := allowedInternalImports[fromRel]
	if !ok {
		// Fail closed for any unknown new package until explicitly authorized in DAG rules.
		return false
	}
	return allowed[toRel]
}

func relPkgPath(pkgPath, modulePath string) string {
	if pkgPath == modulePath {
		return "."
	}
	return strings.TrimPrefix(pkgPath, modulePath+"/")
}

func isThirdPartyImport(imp string) bool {
	first := imp
	if i := strings.IndexByte(imp, '/'); i >= 0 {
		first = imp[:i]
	}
	return strings.Contains(first, ".")
}

func matchesAnyPrefix(imp string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasSuffix(p, "/") {
			if strings.HasPrefix(imp, p) {
				return true
			}
			continue
		}
		if imp == p || strings.HasPrefix(imp, p+"/") {
			return true
		}
	}
	return false
}

func formatPos(fset *token.FileSet, pos token.Pos) string {
	if !pos.IsValid() || fset == nil {
		return ""
	}
	p := fset.Position(pos)
	if p.Filename == "" {
		return ""
	}
	return fmt.Sprintf("%s:%d", filepath.Base(p.Filename), p.Line)
}

func isPackageLevelObject(obj types.Object) bool {
	if fn, ok := obj.(*types.Func); ok {
		sig, ok := fn.Type().(*types.Signature)
		return ok && sig.Recv() == nil
	}
	return obj.Parent() == obj.Pkg().Scope()
}

func isCgoGeneratedFile(filename string) bool {
	base := filepath.Base(filename)
	return strings.Contains(base, "_cgo_") || strings.HasPrefix(filename, "cgo-")
}
