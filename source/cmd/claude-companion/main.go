//go:build unix

// Command claude-companion lets Verity use the Claude subscription of the person running
// it, through their own installed and unmodified Claude Code CLI (decision A-08, proposal
// in docs/decisions.md).
//
// The person starts it in a terminal, outside Verity's App Sandbox. It listens only on
// the fixed loopback address 127.0.0.1:42874 and answers a small OpenAI-compatible API:
//
//	GET  /v1/models            the Claude Code model aliases it accepts
//	POST /v1/chat/completions  one completion, run as one `claude -p` process
//
// Every request needs the companion key as a bearer token. The key is created on first
// start, kept in a 0600 file, and pasted into Verity's secure key prompt once.
//
// Each run disables everything Claude Code would otherwise load or do on this Mac:
// --safe-mode (no CLAUDE.md, hooks, plugins, MCP servers, skills or memory), --tools ""
// (no Bash, file or web tools), --strict-mcp-config, --disable-slash-commands and
// --no-session-persistence, in an empty temporary working directory, with telemetry,
// error reports and surveys turned off. Sign-in stays with the CLI: the companion never
// reads, stores or forwards Claude credentials.
//
// With -https-proxy set to Tor's HTTPTunnelPort (an HTTP CONNECT proxy), the CLI's own
// traffic goes through Tor. Claude Code does not support SOCKS proxies.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

// listenAddr is fixed so Verity can recognise this relay by origin and treat it as a
// hosted destination, and so internal/archtest can pin the listener (DA-17).
const listenAddr = "127.0.0.1:42874"

func main() {
	log.SetFlags(log.LstdFlags | log.Lmsgprefix)
	log.SetPrefix("claude-companion: ")

	defaultKeyFile := ""
	if dir, err := os.UserConfigDir(); err == nil {
		defaultKeyFile = filepath.Join(dir, "verity-claude-companion", "key")
	}
	claudePath := flag.String("claude", "", "path to the claude executable (default: found on PATH)")
	keyFile := flag.String("key-file", defaultKeyFile, "file that holds the companion key (created with mode 0600)")
	httpsProxy := flag.String("https-proxy", "", "HTTP CONNECT proxy for the CLI's traffic, e.g. Tor's HTTPTunnelPort http://127.0.0.1:9080")
	timeout := flag.Duration("timeout", 3*time.Minute, "maximum time for one claude run")
	showKey := flag.Bool("show-key", false, "print the companion key and exit")
	flag.Parse()

	key, created, err := loadOrCreateKey(*keyFile)
	if err != nil {
		log.Fatalf("companion key: %v", err)
	}
	if *showKey {
		fmt.Println(key)
		return
	}

	bin := *claudePath
	if bin == "" {
		bin, err = lookPathClaude()
		if err != nil {
			log.Fatalf("claude CLI not found on PATH; install and sign in to Claude Code, or pass -claude: %v", err)
		}
	}
	if signedIn, ok := checkSignedIn(context.Background(), bin); ok && !signedIn {
		log.Printf("warning: Claude Code is not signed in. Run `claude` once, sign in with your Claude account, then try again. Requests fail until then.")
	} else if !ok {
		log.Printf("note: could not read Claude Code's sign-in state with `claude auth status`")
	}
	proxy, err := validateProxy(*httpsProxy)
	if err != nil {
		log.Fatalf("-https-proxy: %v", err)
	}

	r := &runner{bin: bin, httpsProxy: proxy, timeout: *timeout}
	srv := &http.Server{
		Handler:           newHandler(key, r),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      *timeout + 30*time.Second,
		IdleTimeout:       60 * time.Second,
	}

	ln, err := net.Listen("tcp", "127.0.0.1:42874")
	if err != nil {
		log.Fatalf("listen on %s: %v (is another companion running?)", listenAddr, err)
	}

	log.Printf("listening on http://%s/v1 using %s", listenAddr, bin)
	if proxy != "" {
		log.Printf("Claude Code traffic goes through HTTPS proxy %s", proxy)
	} else {
		log.Printf("no -https-proxy set: Claude Code connects to Anthropic directly, not through Tor")
	}
	if created {
		log.Printf("created a new companion key in %s", *keyFile)
	}
	log.Printf("in Verity, choose the Claude Code preset and paste this key when asked for the API key:\n\n    %s\n", key)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutdownCtx)
	}()
	if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("serve: %v", err)
	}
}
