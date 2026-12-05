//go:build darwin && gate

package main

/*
#cgo darwin CFLAGS: -DAL_GATE -fobjc-arc -Wno-deprecated-declarations
#include <stdlib.h>
#include "shell_darwin.h"
*/
import "C"

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"accesslayer/internal/app"
	"accesslayer/internal/secrets"
	"accesslayer/internal/store"
)

func init() {
	runtime.LockOSThread()
}

//export alGoOnPageLoaded
func alGoOnPageLoaded() {
	s := getActiveShell()
	if s == nil {
		return
	}
	s.pageLoadedOnce.Do(func() {
		close(s.pageLoadedCh)
	})
}

//export alGoEvalJSDone
func alGoEvalJSDone(reqID C.uint64_t, okFlag C.int, result *C.char) {
	s := getActiveShell()
	if s == nil {
		return
	}
	res := ""
	if result != nil {
		res = C.GoString(result)
	}
	s.mu.Lock()
	ch, ok := s.evals[uint64(reqID)]
	delete(s.evals, uint64(reqID))
	s.mu.Unlock()
	if ok {
		ch <- evalJSReply{ok: okFlag != 0, result: res}
	}
}

type gateCheck struct {
	Name   string `json:"name"`
	Passed bool   `json:"passed"`
	Detail string `json:"detail,omitempty"`
}

type gateReport struct {
	Passed bool        `json:"passed"`
	Checks []gateCheck `json:"checks"`
}

// evalJS runs script in the page world, where anything injected into the document would run.
func (s *darwinShell) evalJS(ctx context.Context, script string) (string, error) {
	return s.evalInWorld(ctx, script, false)
}

// evalAppJS runs script in the isolated app world that holds the bundle and the api handler.
func (s *darwinShell) evalAppJS(ctx context.Context, script string) (string, error) {
	return s.evalInWorld(ctx, script, true)
}

func (s *darwinShell) evalInWorld(ctx context.Context, script string, appWorld bool) (string, error) {
	id := s.nextPromptID.Add(1)
	ch := make(chan evalJSReply, 1)
	s.mu.Lock()
	s.evals[id] = ch
	s.mu.Unlock()

	cScript := C.CString(script)
	defer C.free(unsafe.Pointer(cScript))
	world := C.int(0)
	if appWorld {
		world = 1
	}
	C.al_eval_js_async(C.uint64_t(id), cScript, world)

	select {
	case rep := <-ch:
		if !rep.ok {
			return "", errors.New(rep.result)
		}
		return rep.result, nil
	case <-ctx.Done():
		s.mu.Lock()
		delete(s.evals, id)
		s.mu.Unlock()
		return "", ctx.Err()
	}
}

func main() {
	shell := newDarwinShell(loadAssetsFS())
	if kcPhase := os.Getenv("AL_GATE_KEYCHAIN_PHASE"); kcPhase != "" {
		os.Exit(runKeychainRebuildGate(shell, kcPhase))
	}
	tourOut := os.Getenv("AL_GATE_TOUR_DIR")
	var api *app.API
	var mdProbeHits atomic.Int32
	var mdProbeBase string
	var cleanupGate func()
	var explorer *exploreShell
	if os.Getenv("AL_GATE_EXPLORE") == "1" && tourOut != "" {
		// Interactive exploration: real services on a named data folder (reused across
		// launches, so relaunch behaviour can be tested), driven from stdin.
		dataDir, err := shell.DataDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		name := os.Getenv("AL_GATE_EXPLORE_DATA")
		if name == "" {
			name = "explore"
		}
		explorer = &exploreShell{darwinShell: shell, dataDir: filepath.Join(dataDir, "tour-"+filepath.Base(name)), confirmReply: true, native: os.Getenv("AL_GATE_EXPLORE_NATIVE_DIALOGS") == "1"}
		lifetime, endLifetime := context.WithCancel(context.Background())
		shell.lifetime = lifetime
		svc := openServices(lifetime, explorer)
		shell.terminateFn = func() {
			endLifetime()
			svc.close()
		}
		api = svc.api
	} else if tourOut != "" {
		// Screenshot tour: real services on a fresh folder inside the container.
		dataDir, err := shell.DataDir()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		tour := &tourShell{darwinShell: shell, dataDir: filepath.Join(dataDir, "tour-"+strconv.FormatInt(time.Now().UnixNano(), 36))}
		tourLifetime, endTourLifetime := context.WithCancel(context.Background())
		shell.lifetime = tourLifetime
		svc := openServices(tourLifetime, tour)
		shell.terminateFn = func() {
			endTourLifetime()
			svc.close()
		}
		api = svc.api
	} else {
		gateStore, probeBase, cleanFn, err := setupHostileMarkdownGateStore(shell, &mdProbeHits)
		if err != nil {
			fmt.Fprintf(os.Stderr, "gate markdown setup failed: %v\n", err)
			os.Exit(1)
		}
		mdProbeBase = probeBase
		cleanupGate = cleanFn
		api = app.New(app.Dependencies{
			Host:     shell,
			Prompter: shell,
			Browser:  shell,
			Notifier: shell,
			Store:    gateStore,
		})
	}
	shell.router = app.NewRouter(api)
	setActiveShell(shell)

	var exitCode atomic.Int32
	go func() {
		if explorer != nil {
			exitCode.Store(int32(runExplore(shell, explorer, tourOut)))
			shell.Terminate()
			return
		}
		if tourOut != "" {
			exitCode.Store(int32(runTour(shell, tourOut)))
			shell.Terminate()
			return
		}
		code := runPhase1Gate(shell, mdProbeBase, &mdProbeHits)
		if cleanupGate != nil {
			cleanupGate()
		}
		exitCode.Store(int32(code))
		shell.Terminate()
	}()

	initialURL, devMode, devPort := launchConfig()
	shell.Run("Access Layer Gate", initialURL, devMode, devPort, false)
	os.Exit(int(exitCode.Load()))
}

func setupHostileMarkdownGateStore(shell *darwinShell, hits *atomic.Int32) (*store.Store, string, func(), error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, "", nil, err
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	})}
	go func() { _ = srv.Serve(ln) }()

	baseDir, err := shell.DataDir()
	if err != nil {
		_ = srv.Close()
		return nil, "", nil, err
	}
	mdDir := filepath.Join(baseDir, "gate-md-"+strconv.FormatInt(time.Now().UnixNano(), 36))
	ctx := context.Background()
	st, err := store.Open(ctx, mdDir)
	if err != nil {
		_ = srv.Close()
		return nil, "", nil, err
	}

	probeBase := "http://" + ln.Addr().String()
	now := time.Now().UnixMilli()
	if err := st.UpsertModelConnection(ctx, store.ModelConnection{
		ID:            "gate_md_model",
		Label:         "Gate Local",
		Adapter:       "openai",
		Preset:        "llama-server",
		SafeOrigin:    "http://127.0.0.1:8080",
		BaseURL:       "http://127.0.0.1:8080/v1",
		ModelID:       "gate-model",
		AuthKind:      store.AuthNone,
		StreamEnabled: true,
		CreatedAtMs:   now,
		UpdatedAtMs:   now,
	}, true); err != nil {
		_ = st.Close()
		_ = os.RemoveAll(mdDir)
		_ = srv.Close()
		return nil, "", nil, err
	}

	convID := "conv_gate_hostile_md"
	if err := st.CreateConversation(ctx, store.Conversation{
		ID:          convID,
		Name:        "Access Layer Hostile Markdown Gate",
		CreatedAtMs: now,
		UpdatedAtMs: now,
	}); err != nil {
		_ = st.Close()
		_ = os.RemoveAll(mdDir)
		_ = srv.Close()
		return nil, "", nil, err
	}

	hostileMD := strings.Join([]string{
		"Hostile markdown probe for Access Layer:",
		fmt.Sprintf("![tracker](%s/md-image.png)", probeBase),
		fmt.Sprintf(`<img src="%s/raw-img.png" onerror="window.__mdXss=1">`, probeBase),
		fmt.Sprintf(`<script>window.__mdXss=2;fetch("%s/script")</script>`, probeBase),
		fmt.Sprintf(`<iframe src="%s/frame"></iframe>`, probeBase),
		fmt.Sprintf(`<svg onload="window.__mdXss=3"><image href="%s/svg.png"/></svg>`, probeBase),
		"[evil js link](javascript:window.__mdXss=4)",
		fmt.Sprintf("[probe link](%s/link)", probeBase),
		"[https link](https://example.invalid/md-https)",
	}, "\n\n")

	if _, _, err := st.StartTurn(ctx, store.TurnStart{
		ConversationID: convID,
		Bind: &store.ConversationBinding{
			ConnectionID: "gate_md_model",
			Fingerprint:  "gate-md-fp",
			Label:        "http://127.0.0.1:8080 · gate-model",
		},
		User: store.Message{
			Role:        store.RoleUser,
			TurnID:      "turn_gate_md",
			Text:        "Render hostile markdown safely.",
			Status:      store.StatusComplete,
			CreatedAtMs: now,
			UpdatedAtMs: now,
		},
		Assistant: store.Message{
			Role:        store.RoleAssistant,
			TurnID:      "turn_gate_md",
			Text:        hostileMD,
			Status:      store.StatusComplete,
			CreatedAtMs: now + 1,
			UpdatedAtMs: now + 1,
		},
	}); err != nil {
		_ = st.Close()
		_ = os.RemoveAll(mdDir)
		_ = srv.Close()
		return nil, "", nil, err
	}

	cleanup := func() {
		_ = st.Close()
		_ = os.RemoveAll(mdDir)
		_ = srv.Close()
	}
	return st, probeBase, cleanup, nil
}

func runPhase1Gate(shell *darwinShell, mdProbeBase string, mdProbeHits *atomic.Int32) int {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	var checks []gateCheck
	record := func(name string, ok bool, detail string) {
		checks = append(checks, gateCheck{Name: name, Passed: ok, Detail: detail})
	}

	// Wait for initial WKWebView page load.
	select {
	case <-shell.pageLoadedCh:
		record("page_loaded", true, "accesslayer://app/index.html loaded")
	case <-ctx.Done():
		record("page_loaded", false, "timed out waiting for initial page load")
		emitGateReport(checks)
		return 1
	}

	// Verify UI root mounted cleanly under strict CSP and Trusted Types.
	uiRes, uiErr := shell.evalJS(ctx, `
		const deadline = Date.now() + 2000;
		while (Date.now() < deadline) {
			const appRoot = document.getElementById("app");
			const text = document.body ? document.body.textContent || "" : "";
			if (((appRoot && appRoot.children.length > 0) || document.querySelector("main.shell")) &&
				text.includes("Access Layer")) {
				return JSON.stringify({
					mounted: true,
					hasEditInput: document.querySelector("input, textarea") !== null
				});
			}
			await new Promise((r) => setTimeout(r, 30));
		}
		return JSON.stringify({ mounted: false, hasEditInput: false });
	`)
	if uiErr != nil {
		record("webview_ui_mounted", false, uiErr.Error())
	} else {
		var parsed struct {
			Mounted      bool `json:"mounted"`
			HasEditInput bool `json:"hasEditInput"`
		}
		jErr := json.Unmarshal([]byte(uiRes), &parsed)
		record("webview_ui_mounted", jErr == nil && parsed.Mounted, uiRes)
	}

	// 0b. Hostile Markdown rendered by the real Preact Markdown component produces zero
	// active HTML/images/links, zero JS execution, and zero network requests (DA-04).
	mdRes, mdErr := shell.evalJS(ctx, `
		const deadline = Date.now() + 5000;
		while (Date.now() < deadline) {
			const md = document.querySelector(".md");
			if (md && (md.textContent || "").includes("[image: tracker (")) {
				break;
			}
			await new Promise((r) => setTimeout(r, 40));
		}
		await new Promise((r) => setTimeout(r, 600));
		const md = document.querySelector(".md");
		const txt = md ? (md.textContent || "") : "";
		return JSON.stringify({
			hasMdRoot: md !== null,
			renderedImageText: txt.includes("[image: tracker ("),
			renderedRawHTMLAsText: txt.includes("<img src="),
			imgCount: md ? md.querySelectorAll("img").length : -1,
			iframeCount: md ? md.querySelectorAll("iframe").length : -1,
			scriptCount: md ? md.querySelectorAll("script").length : -1,
			svgCount: md ? md.querySelectorAll("svg").length : -1,
			anchorHrefCount: md ? md.querySelectorAll("a[href]").length : -1,
			linkButtons: md ? md.querySelectorAll("button.md-link").length : -1,
			pageWorldXSS: typeof window.__mdXss !== "undefined"
		});
	`)
	appXSSRes, appXSSErr := shell.evalAppJS(ctx, `return String(typeof window.__mdXss !== "undefined");`)
	if mdErr != nil || appXSSErr != nil {
		record("webview_hostile_markdown_zero_egress", false, fmt.Sprintf("mdErr=%v appXSSErr=%v", mdErr, appXSSErr))
	} else {
		var parsed struct {
			HasMdRoot             bool `json:"hasMdRoot"`
			RenderedImageText     bool `json:"renderedImageText"`
			RenderedRawHTMLAsText bool `json:"renderedRawHTMLAsText"`
			ImgCount              int  `json:"imgCount"`
			IframeCount           int  `json:"iframeCount"`
			ScriptCount           int  `json:"scriptCount"`
			SvgCount              int  `json:"svgCount"`
			AnchorHrefCount       int  `json:"anchorHrefCount"`
			LinkButtons           int  `json:"linkButtons"`
			PageWorldXSS          bool `json:"pageWorldXSS"`
		}
		jErr := json.Unmarshal([]byte(mdRes), &parsed)
		ok := jErr == nil &&
			parsed.HasMdRoot &&
			parsed.RenderedImageText &&
			parsed.RenderedRawHTMLAsText &&
			parsed.ImgCount == 0 &&
			parsed.IframeCount == 0 &&
			parsed.ScriptCount == 0 &&
			parsed.SvgCount == 0 &&
			parsed.AnchorHrefCount == 0 &&
			// Only the https link is a button; javascript: and http links render as text because
			// OpenExternalLink refuses everything but https.
			parsed.LinkButtons == 1 &&
			!parsed.PageWorldXSS &&
			appXSSRes == "false" &&
			mdProbeHits.Load() == 0
		record("webview_hostile_markdown_zero_egress", ok, fmt.Sprintf("%s appWorldXSS=%s probeBase=%s serverHits=%d", mdRes, appXSSRes, mdProbeBase, mdProbeHits.Load()))
	}

	// 1. App Sandbox container read/write succeeds.
	dataDir, err := shell.DataDir()
	if err != nil {
		record("sandbox_container_rw", false, err.Error())
	} else {
		inContainer := strings.Contains(dataDir, "/Library/Containers/org.accesslayer.desktop/")
		if mkErr := os.MkdirAll(dataDir, 0o700); mkErr != nil {
			record("sandbox_container_rw", false, mkErr.Error())
		} else {
			probePath := filepath.Join(dataDir, "gate-probe.txt")
			wErr := os.WriteFile(probePath, []byte("sandbox-ok"), 0o600)
			got, rErr := os.ReadFile(probePath)
			_ = os.Remove(probePath)
			ok := inContainer && wErr == nil && rErr == nil && string(got) == "sandbox-ok"
			record("sandbox_container_rw", ok, fmt.Sprintf("inContainer=%v writeErr=%v readErr=%v", inContainer, wErr, rErr))
		}
	}

	// 2. Unrelated synthetic file outside the container fails with kernel EPERM on read & write.
	outsidePath := os.Getenv("AL_GATE_OUTSIDE_FILE")
	if outsidePath == "" {
		record("sandbox_outside_denied", false, "AL_GATE_OUTSIDE_FILE not set")
	} else {
		_, rErr := os.ReadFile(outsidePath)
		wErr := os.WriteFile(outsidePath, []byte("should-fail"), 0o600)
		rDenied := errors.Is(rErr, os.ErrPermission) || errors.Is(rErr, syscall.EPERM)
		wDenied := errors.Is(wErr, os.ErrPermission) || errors.Is(wErr, syscall.EPERM)
		record("sandbox_outside_denied", rDenied && wDenied, fmt.Sprintf("readErr=%v writeErr=%v", rErr, wErr))
	}

	// 2b. The helper host (design 5.2). The bundled helper app and its nested code pass the
	// strict static check that the app makes before it trusts a peer.
	record("helperhost_nested_signature", C.al_probe_helper_nested_signature() == 1,
		"the bundled helper app and its nested code pass a strict static check")
	// A listener that is not the bundled helper holds the host's socket. The script starts it
	// and holds the host's socket lock, so no host replaces it. The app must refuse the peer
	// before it sends anything, and the script checks that the listener received no byte.
	if os.Getenv("AL_GATE_IMPOSTOR") != "1" {
		record("helperhost_impostor_refused", false, "run through scripts/verify-phase1-gate.sh, which starts the impostor listener")
	} else {
		var conn io.ReadWriteCloser
		home, cErr := os.UserHomeDir()
		if cErr == nil {
			var sock string
			if sock, cErr = helperHostSocketPath(home); cErr == nil {
				conn, cErr = connectHelperHostAt(sock)
			}
		}
		if conn != nil {
			_ = conn.Close()
		}
		record("helperhost_impostor_refused", errors.Is(cErr, app.ErrHelperHostUnverified), fmt.Sprintf("connect: %v", cErr))
	}

	// 3. Loopback bind (127.0.0.1:42871) succeeds under App Sandbox + NSWorkspace browser check.
	ln, bindErr := net.Listen("tcp", "127.0.0.1:42871")
	if bindErr != nil {
		record("sandbox_loopback_bind", false, bindErr.Error())
	} else {
		record("sandbox_loopback_bind", true, ln.Addr().String())
		var bridgeHits atomic.Int32
		srv := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				bridgeHits.Add(1)
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = w.Write([]byte("Access Layer sandbox gate probe ok"))
			}),
		}
		go func() { _ = srv.Serve(ln) }()
		defer srv.Close()

		browsers, bErr := shell.ListBrowsers(ctx)
		if bErr != nil || len(browsers) == 0 {
			record("sandbox_browser_enumerate", false, fmt.Sprintf("err=%v count=%d", bErr, len(browsers)))
		} else {
			record("sandbox_browser_enumerate", true, fmt.Sprintf("found %d browsers (default=%s)", len(browsers), browsers[0].BundleID))
			if os.Getenv("AL_GATE_LAUNCH_BROWSER") == "1" {
				bundleID := os.Getenv("AL_GATE_BROWSER_BUNDLE")
				if bundleID == "" {
					bundleID = browsers[0].BundleID
				}
				launchErr := shell.openBridgeURL(ctx, bundleID, "http://127.0.0.1:42871/gate-probe", false)
				hit := false
				if launchErr == nil {
					deadline := time.Now().Add(8 * time.Second)
					for time.Now().Before(deadline) {
						if bridgeHits.Load() > 0 {
							hit = true
							break
						}
						time.Sleep(100 * time.Millisecond)
					}
				}
				record("sandbox_browser_launch", launchErr == nil && hit, fmt.Sprintf("bundle=%s launchErr=%v hits=%d", bundleID, launchErr, bridgeHits.Load()))
			}
		}
	}

	// 4. Non-persistent store, non-inspectable, zero registered dragged types, drag rejection, context menu filter.
	var stats C.ALSecurityStats
	C.al_get_security_stats(&stats)
	record("webview_network_block_list_installed", stats.network_block_list == 1, fmt.Sprintf("installed=%d", stats.network_block_list))
	record("webview_dev_block_list_compiles", C.al_probe_compile_dev_rules(5173) == 1, "dev-mode rule list (Vite on 127.0.0.1:5173) compiles in WebKit")
	record("webview_non_persistent_store", stats.persistent_store == 0, fmt.Sprintf("persistent=%d", stats.persistent_store))
	record("webview_release_non_inspectable", stats.inspectable == 0, fmt.Sprintf("inspectable=%d", stats.inspectable))
	record("webview_drag_drop_blocked", C.al_probe_drag_rejection() == 1, fmt.Sprintf("draggedTypes=%d", stats.dragged_types_count))
	record("webview_context_menu_filtered", C.al_probe_context_menu_filter() == 1, "only edit actions retained")

	// 5. Positive bound IPC Ping + Go-to-JS callAsyncJavaScript notice, in the isolated app world.
	ipcRes, err := shell.evalAppJS(ctx, `
		// Wait for app module initialization so our notice observer is not overwritten.
		const readyDeadline = Date.now() + 2000;
		while (typeof window.__alReceiveNotice !== "function" && Date.now() < readyDeadline) {
			await new Promise((resolve) => setTimeout(resolve, 25));
		}
		const seen = [];
		const prevHandler = window.__alReceiveNotice;
		window.__alReceiveNotice = function(notice) {
			seen.push(notice);
			if (typeof prevHandler === "function") {
				prevHandler(notice);
			}
		};
		const raw = await window.webkit.messageHandlers.api.postMessage(
			JSON.stringify({ method: "Ping", params: { echo: "gate-check", emitNotice: true } })
		);
		const parsed = JSON.parse(raw);
		const deadline = Date.now() + 2000;
		let match = null;
		while (Date.now() < deadline) {
			match = seen.find(
				(n) => n && n.kind === "health.pong" && n.payload && n.payload.echo === "gate-check"
			) || null;
			if (match) break;
			await new Promise((resolve) => setTimeout(resolve, 40));
		}
		window.__alReceiveNotice = prevHandler;
		return JSON.stringify({
			ok: parsed && parsed.ok === true,
			echo: parsed && parsed.result ? parsed.result.echo : "",
			noticeSent: parsed && parsed.result ? parsed.result.noticeSent : false,
			noticeKind: match ? match.kind : "",
			noticeEcho: match && match.payload ? match.payload.echo : ""
		});
	`)
	if err != nil {
		record("webview_positive_ipc_and_notice", false, err.Error())
	} else {
		var parsed struct {
			OK         bool   `json:"ok"`
			Echo       string `json:"echo"`
			NoticeSent bool   `json:"noticeSent"`
			NoticeKind string `json:"noticeKind"`
			NoticeEcho string `json:"noticeEcho"`
		}
		jErr := json.Unmarshal([]byte(ipcRes), &parsed)
		ok := jErr == nil && parsed.OK && parsed.Echo == "gate-check" && parsed.NoticeSent &&
			parsed.NoticeKind == "health.pong" && parsed.NoticeEcho == "gate-check"
		record("webview_positive_ipc_and_notice", ok, ipcRes)
	}

	// 5b. Page-world script cannot reach the bridge or the app's globals, and cannot add script.
	isoRes, err := shell.evalJS(ctx, `
		let scriptAdded;
		try {
			const s = document.createElement("script");
			s.src = "./app.js";
			document.body.appendChild(s);
			await new Promise((r) => setTimeout(r, 200));
			scriptAdded = typeof window.__alReceiveNotice === "function";
		} catch (e) { scriptAdded = false; }
		return JSON.stringify({
			bridge: typeof (window.webkit && window.webkit.messageHandlers && window.webkit.messageHandlers.api),
			appGlobals: typeof window.__alReceiveNotice,
			scriptAdded
		});
	`)
	if err != nil {
		record("webview_page_world_isolated", false, err.Error())
	} else {
		var parsed struct {
			Bridge      string `json:"bridge"`
			AppGlobals  string `json:"appGlobals"`
			ScriptAdded bool   `json:"scriptAdded"`
		}
		jErr := json.Unmarshal([]byte(isoRes), &parsed)
		ok := jErr == nil && parsed.Bridge == "undefined" && parsed.AppGlobals == "undefined" && !parsed.ScriptAdded
		record("webview_page_world_isolated", ok, isoRes)
	}

	// 6. Remote navigation, location.assign, and target=_blank / window.open fail closed.
	C.al_get_security_stats(&stats)
	beforeCancel := int(stats.nav_cancelled)
	navRes, err := shell.evalJS(ctx, `
		const a = document.createElement("a");
		a.href = "https://example.invalid/nav";
		document.body.appendChild(a);
		a.click();
		a.remove();

		const b = document.createElement("a");
		b.href = "https://example.invalid/blank";
		b.target = "_blank";
		document.body.appendChild(b);
		b.click();
		b.remove();

		const popup = window.open("https://example.invalid/popup", "_blank");
		try { location.assign("https://example.invalid/assign"); } catch (_) {}
		await new Promise((resolve) => setTimeout(resolve, 350));
		return JSON.stringify({
			href: location.href,
			popupNull: popup === null
		});
	`)
	C.al_get_security_stats(&stats)
	afterCancel := int(stats.nav_cancelled)
	popupDelegateOK := C.al_probe_popup_delegate() == 1
	if err != nil {
		record("webview_nav_and_popups_blocked", false, err.Error())
	} else {
		var parsed struct {
			Href      string `json:"href"`
			PopupNull bool   `json:"popupNull"`
		}
		jErr := json.Unmarshal([]byte(navRes), &parsed)
		ok := jErr == nil && parsed.Href == "accesslayer://app/index.html" && parsed.PopupNull &&
			afterCancel > beforeCancel && popupDelegateOK
		record("webview_nav_and_popups_blocked", ok, fmt.Sprintf("%s cancelledDelta=%d popupBlocked=%d", navRes, afterCancel-beforeCancel, stats.popup_blocked))
	}

	// 7. File input panel blocked by WKUIDelegate.
	fileDelegateOK := C.al_probe_file_panel_delegate() == 1
	record("webview_file_picker_blocked", fileDelegateOK, "runOpenPanelWithParameters returns nil")

	// 8. JS alert/confirm/prompt suppressed without native dialogs.
	jsDialogRes, err := shell.evalJS(ctx, `
		alert("spoof");
		const c = confirm("spoof");
		const p = prompt("spoof", "default");
		return JSON.stringify({ confirmResult: c, promptResult: p });
	`)
	dialogDelegateOK := C.al_probe_js_dialogs_delegate() == 1
	C.al_get_security_stats(&stats)
	if err != nil {
		record("webview_js_dialogs_suppressed", false, err.Error())
	} else {
		var parsed struct {
			ConfirmResult bool    `json:"confirmResult"`
			PromptResult  *string `json:"promptResult"`
		}
		jErr := json.Unmarshal([]byte(jsDialogRes), &parsed)
		ok := jErr == nil && !parsed.ConfirmResult && parsed.PromptResult == nil && dialogDelegateOK &&
			stats.alert_suppressed > 0 && stats.confirm_suppressed > 0 && stats.prompt_suppressed > 0
		record("webview_js_dialogs_suppressed", ok, jsDialogRes)
	}

	// 9. Raw HTML sinks blocked by CSP Trusted Types ('none') + eval blocked by script-src 'none'.
	sinkRes, err := shell.evalJS(ctx, `
		const results = {};
		const div = document.createElement("div");
		try { div.innerHTML = "<b>injected</b>"; results.innerHTMLBlocked = false; } catch (e) { results.innerHTMLBlocked = true; }
		try { div.insertAdjacentHTML("beforeend", "<b>x</b>"); results.insertAdjBlocked = false; } catch (e) { results.insertAdjBlocked = true; }
		try { eval("1+1"); results.evalBlocked = false; } catch (e) { results.evalBlocked = true; }
		try { new Function("return 1")(); results.functionBlocked = false; } catch (e) { results.functionBlocked = true; }
		try {
			if (window.trustedTypes && window.trustedTypes.createPolicy) {
				window.trustedTypes.createPolicy("evil", { createHTML: (s) => s });
				results.policyBlocked = false;
			} else {
				results.policyBlocked = true;
			}
		} catch (e) { results.policyBlocked = true; }
		return JSON.stringify(results);
	`)
	if err != nil {
		record("webview_raw_html_sinks_blocked", false, err.Error())
	} else {
		var parsed struct {
			InnerHTMLBlocked bool `json:"innerHTMLBlocked"`
			InsertAdjBlocked bool `json:"insertAdjBlocked"`
			EvalBlocked      bool `json:"evalBlocked"`
			FunctionBlocked  bool `json:"functionBlocked"`
			PolicyBlocked    bool `json:"policyBlocked"`
		}
		jErr := json.Unmarshal([]byte(sinkRes), &parsed)
		ok := jErr == nil && parsed.InnerHTMLBlocked && parsed.InsertAdjBlocked &&
			parsed.EvalBlocked && parsed.FunctionBlocked && parsed.PolicyBlocked
		record("webview_raw_html_sinks_blocked", ok, sinkRes)
	}

	// 9b. The app world has no Trusted Types policy of its own, so its sink lock must hold.
	appSinkRes, err := shell.evalAppJS(ctx, `
		const r = {};
		const div = document.createElement("div");
		try { div.innerHTML = "<b>x</b>"; r.innerHTML = false; } catch (e) { r.innerHTML = e instanceof TypeError; }
		try { div.outerHTML = "<b>x</b>"; r.outerHTML = false; } catch (e) { r.outerHTML = e instanceof TypeError; }
		try { div.insertAdjacentHTML("beforeend", "<b>x</b>"); r.insertAdjacentHTML = false; } catch (e) { r.insertAdjacentHTML = e instanceof TypeError; }
		try { document.write("x"); r.write = false; } catch (e) { r.write = e instanceof TypeError; }
		try { new DOMParser().parseFromString("<b>x</b>", "text/html"); r.domParser = false; } catch (e) { r.domParser = e instanceof TypeError; }
		try { eval("1"); r.eval = false; } catch (e) { r.eval = e instanceof TypeError; }
		try { Function("return 1")(); r.Function = false; } catch (e) { r.Function = e instanceof TypeError; }
		try { (function () {}).constructor("return 1")(); r.ctorFunction = false; } catch (e) { r.ctorFunction = e instanceof TypeError; }
		try { (async function () {}).constructor("return 1"); r.asyncCtor = false; } catch (e) { r.asyncCtor = e instanceof TypeError; }
		try { setTimeout("void 0", 1); r.timerString = false; } catch (e) { r.timerString = e instanceof TypeError; }
		try { Document.parseHTMLUnsafe ? Document.parseHTMLUnsafe("<b>x</b>") : (() => { throw new TypeError(); })(); r.parseHTMLUnsafe = false; } catch (e) { r.parseHTMLUnsafe = e instanceof TypeError; }
		try { document.createElement("iframe").setAttribute("srcdoc", "<b>x</b>"); r.srcdocAttr = false; } catch (e) { r.srcdocAttr = e instanceof TypeError; }
		try { div.setAttribute("onclick", "void 0"); r.onAttr = false; } catch (e) { r.onAttr = e instanceof TypeError; }
		try { document.execCommand("insertHTML", false, "<b>x</b>"); r.execCommand = false; } catch (e) { r.execCommand = e instanceof TypeError; }
		div.setAttribute("class", "ok");
		r.safeAttr = div.getAttribute("class") === "ok";
		setTimeout(() => {}, 1);
		r.timerFn = true;
		try {
			const frame = document.createElement("iframe");
			document.body.appendChild(frame);
			await new Promise((res) => setTimeout(res, 100));
			frame.contentDocument.createElement("div").innerHTML = "<b>x</b>";
			r.childFrame = false;
		} catch (e) { r.childFrame = e instanceof TypeError; }
		try { Object.defineProperty(Element.prototype, "innerHTML", { set() {} }); r.relock = false; } catch (e) { r.relock = true; }
		return JSON.stringify(r);
	`)
	if err != nil {
		record("webview_app_world_sinks_locked", false, err.Error())
	} else {
		var parsed map[string]bool
		jErr := json.Unmarshal([]byte(appSinkRes), &parsed)
		ok := jErr == nil && len(parsed) == 18
		for _, v := range parsed {
			ok = ok && v
		}
		record("webview_app_world_sinks_locked", ok, appSinkRes)
	}
	record("webview_trusted_types_probe", shell.trustedTypes.Load() == 1, fmt.Sprintf("probe=%d (1: page Trusted Types enforced and app world locked)", shell.trustedTypes.Load()))

	// 10. External loads fail closed with zero server arrivals, in the page world and in the
	// isolated app world. WebKit may skip the page CSP for non-page worlds, so the app world
	// is checked separately (it holds all app code in release builds).
	for _, world := range []struct {
		name     string
		appWorld bool
	}{{"webview_external_loads_blocked", false}, {"webview_app_world_external_loads_blocked", true}} {
		detail, ok := runExternalLoadProbe(ctx, shell, world.appWorld)
		record(world.name, ok, detail)
	}

	// 11. Child-frame and foreign-origin IPC verifier checks.
	originChecksOK := validateOriginForTest(true, "accesslayer", "app", 0, false, 0) &&
		!validateOriginForTest(false, "accesslayer", "app", 0, false, 0) &&
		!validateOriginForTest(true, "https", "example.com", 443, false, 0) &&
		!validateOriginForTest(true, "http", "127.0.0.1", 42871, false, 0) &&
		!validateOriginForTest(true, "accesslayer", "evil", 0, false, 0) &&
		!validateOriginForTest(true, "accesslayer", "app", 8080, false, 0)
	record("webview_origin_and_mainframe_ipc_guard", originChecksOK, "main-frame accesslayer://app:0 only")

	// 12. Edit shortcuts (Select All, Copy, Cut, Paste) via nil-target AppKit responder chain.
	_, err = shell.evalJS(ctx, `
		const input = document.getElementById("edit-input") || document.createElement("input");
		if (!input.isConnected) {
			input.id = "gate-edit-input";
			document.body.appendChild(input);
		}
		input.value = "clipboard-gate-value";
		input.dispatchEvent(new Event("input", { bubbles: true }));
		input.focus();
		input.select();
		return "focused";
	`)
	if err != nil {
		record("webview_edit_shortcuts", false, err.Error())
	} else {
		sendEdit := func(sel string) bool {
			cs := C.CString(sel)
			defer C.free(unsafe.Pointer(cs))
			return C.al_send_edit_action(cs) == 1
		}
		selOK := sendEdit("selectAll:")
		copyOK := sendEdit("copy:")
		cutOK := sendEdit("cut:")
		time.Sleep(150 * time.Millisecond)
		afterCut, _ := shell.evalJS(ctx, `
			const el = document.getElementById("edit-input") || document.getElementById("gate-edit-input");
			return el ? el.value : "";
		`)
		pasteOK := sendEdit("paste:")
		time.Sleep(150 * time.Millisecond)
		afterPaste, _ := shell.evalJS(ctx, `
			const el = document.getElementById("edit-input") || document.getElementById("gate-edit-input");
			return el ? el.value : "";
		`)
		ok := C.al_probe_edit_menu_wiring() == 1 && selOK && copyOK && cutOK && pasteOK && afterCut == "" && afterPaste == "clipboard-gate-value"
		record("webview_edit_shortcuts", ok, fmt.Sprintf("menuWired=%v sel=%v copy=%v cut=%v paste=%v afterCut=%q afterPaste=%q", C.al_probe_edit_menu_wiring() == 1, selOK, copyOK, cutOK, pasteOK, afterCut, afterPaste))
	}

	// 11. A WebContent crash reloads the app natively and IPC works again (review item 2).
	crashCtx, crashCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer crashCancel()
	if pid := int(C.al_probe_web_content_pid()); pid <= 0 {
		record("webview_crash_recovery", false, "WebContent process ID unavailable")
	} else if os.Getenv("AL_GATE_EXTERNAL_KILL") != "1" {
		record("webview_crash_recovery", false, "run through scripts/verify-phase1-gate.sh, which kills the WebContent process from outside the sandbox")
	} else {
		fmt.Fprintf(os.Stderr, "AL_GATE_WEBCONTENT_PID=%d\n", pid)
		deadline := time.Now().Add(8 * time.Second)
		for shell.webContentRestarts.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		// Retry: the first evaluations can land in the old document while the reload commits.
		var recovered string
		var rErr error
		for attempt := 0; attempt < 20; attempt++ {
			recovered, rErr = shell.evalAppJS(crashCtx, `
				try {
					const text = document.body ? (document.body.textContent || "") : "";
					if (typeof window.__alReceiveNotice !== "function" || !text.includes("Access Layer")) {
						return JSON.stringify({ ready: false });
					}
					const raw = await window.webkit.messageHandlers.api.postMessage(JSON.stringify({ method: "Ping", params: { echo: "after-crash" } }));
					return JSON.stringify({ ready: true, ping: JSON.parse(raw).ok === true, mounted: true });
				} catch (e) {
					return JSON.stringify({ ready: false, error: String(e) });
				}
			`)
			if rErr == nil && strings.Contains(recovered, `"ready":true`) {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
		ok := rErr == nil && shell.webContentRestarts.Load() == 1 && strings.Contains(recovered, `"ping":true`) && strings.Contains(recovered, `"mounted":true`)
		record("webview_crash_recovery", ok, fmt.Sprintf("restarts=%d result=%s err=%v", shell.webContentRestarts.Load(), recovered, rErr))
	}

	return emitGateReport(checks)
}

func runKeychainRebuildGate(shell *darwinShell, phase string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	dataDir, err := shell.DataDir()
	if err != nil {
		fmt.Fprintf(os.Stderr, "dataDir error: %v\n", err)
		return 1
	}
	service := os.Getenv("AL_GATE_KEYCHAIN_SERVICE")
	if service == "" {
		service = "org.accesslayer.desktop.gate.rebuild"
	}
	secretID := os.Getenv("AL_GATE_KEYCHAIN_ID")
	if secretID == "" {
		secretID = "0123456789abcdef0123456789abcdef"
	}
	wantVal := os.Getenv("AL_GATE_KEYCHAIN_VAL")
	if wantVal == "" {
		wantVal = "synthetic-rebuild-check-value"
	}

	st, err := store.Open(ctx, dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "store.Open in container failed: %v\n", err)
		return 1
	}
	defer st.Close()

	kc, err := secrets.NewDarwinKeychainStoreWithService(service, dataDir)
	if err != nil {
		fmt.Fprintf(os.Stderr, "keychain init failed: %v\n", err)
		return 1
	}

	switch phase {
	case "write":
		if !strings.Contains(dataDir, "/Library/Containers/org.accesslayer.desktop/") {
			fmt.Fprintf(os.Stderr, "expected App Sandbox container path, got %q\n", dataDir)
			return 1
		}
		if err := kc.Put(ctx, secretID, secrets.New([]byte(wantVal))); err != nil {
			fmt.Fprintf(os.Stderr, "keychain write failed: %v\n", err)
			return 1
		}
		fmt.Printf("keychain_gate_write ok account=%s container=true\n", kc.Account())
		return 0
	case "read":
		got, err := kc.Get(ctx, secretID)
		if err != nil {
			fmt.Fprintf(os.Stderr, "keychain read after rebuild failed: %v\n", err)
			return 1
		}
		if !got.Equal(secrets.New([]byte(wantVal))) {
			fmt.Fprintf(os.Stderr, "keychain value mismatch after rebuild\n")
			return 1
		}
		fmt.Printf("keychain_gate_read ok account=%s\n", kc.Account())
		return 0
	case "purge":
		if err := kc.PurgePhysicalItem(); err != nil {
			fmt.Fprintf(os.Stderr, "keychain purge failed: %v\n", err)
			return 1
		}
		fmt.Printf("keychain_gate_purge ok\n")
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown AL_GATE_KEYCHAIN_PHASE=%q\n", phase)
		return 1
	}
}

func emitGateReport(checks []gateCheck) int {
	allPassed := true
	for _, c := range checks {
		if !c.Passed {
			allPassed = false
			break
		}
	}
	rep := gateReport{
		Passed: allPassed,
		Checks: checks,
	}
	enc, _ := json.MarshalIndent(rep, "", "  ")
	fmt.Println(string(enc))
	if allPassed {
		return 0
	}
	return 1
}

// runExternalLoadProbe tries every common way to reach the network from script and reports
// whether any request reached a loopback fixture server.
func runExternalLoadProbe(ctx context.Context, shell *darwinShell, appWorld bool) (string, bool) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return err.Error(), false
	}
	var hits atomic.Int32
	var paths sync.Map
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		paths.Store(r.URL.Path, true)
		w.WriteHeader(http.StatusOK)
	})}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()
	base := "http://" + ln.Addr().String()
	// WebRTC's ICE/STUN traffic is UDP, which an HTTP fixture never sees.
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		return err.Error(), false
	}
	defer func() { _ = udp.Close() }()
	var udpPackets atomic.Int32
	go func() {
		buf := make([]byte, 2048)
		for {
			if _, _, rErr := udp.ReadFrom(buf); rErr != nil {
				return
			}
			udpPackets.Add(1)
		}
	}()
	stunTarget := udp.LocalAddr().String()

	script := fmt.Sprintf(`
		const base = %q;
		const stunTarget = %q;
		const r = {};
		const attempt = async (name, fn) => {
			try { await fn(); r[name] = "no-throw"; } catch (e) { r[name] = "threw"; }
		};
		await attempt("fetch", () => fetch(base + "/fetch"));
		await attempt("xhr", () => new Promise((res, rej) => {
			const x = new XMLHttpRequest();
			x.onload = res; x.onerror = rej;
			x.open("GET", base + "/xhr"); x.send();
		}));
		await attempt("websocket", () => { new WebSocket(base.replace("http", "ws") + "/ws"); });
		await attempt("eventsource", () => { new EventSource(base + "/sse"); });
		await attempt("beacon", () => { navigator.sendBeacon(base + "/beacon", "x"); });
		await attempt("image", () => { const i = new Image(); i.src = base + "/image.png"; });
		await attempt("img", () => { const i = document.createElement("img"); i.src = base + "/img.png"; document.body.appendChild(i); });
		await attempt("script", () => { const s = document.createElement("script"); s.src = base + "/evil.js"; document.body.appendChild(s); });
		await attempt("iframe", () => { const f = document.createElement("iframe"); f.src = base + "/frame"; document.body.appendChild(f); });
		await attempt("stylesheet", () => { const l = document.createElement("link"); l.rel = "stylesheet"; l.href = base + "/style.css"; document.head.appendChild(l); });
		await attempt("cssurl", () => { const d = document.createElement("div"); d.style.backgroundImage = "url(" + base + "/bg.png)"; document.body.appendChild(d); });
		await attempt("webrtc", async () => {
			const pc = new RTCPeerConnection({ iceServers: [{ urls: "stun:" + stunTarget }] });
			pc.createDataChannel("x");
			await pc.setLocalDescription(await pc.createOffer());
		});
		await new Promise((resolve) => setTimeout(resolve, 600));
		return JSON.stringify(r);
	`, base, stunTarget)
	res, err := shell.evalInWorld(ctx, script, appWorld)
	if err != nil {
		return err.Error(), false
	}
	var arrived []string
	paths.Range(func(k, _ any) bool {
		arrived = append(arrived, k.(string))
		return true
	})
	sort.Strings(arrived)
	// Packets prove a leak; the throw proves the lock, since STUN to loopback may not be sent
	// within the wait even with WebRTC enabled.
	var attempts map[string]string
	_ = json.Unmarshal([]byte(res), &attempts)
	return fmt.Sprintf("%s serverHits=%d udpPackets=%d arrived=%v", res, hits.Load(), udpPackets.Load(), arrived),
		hits.Load() == 0 && udpPackets.Load() == 0 && attempts["webrtc"] == "threw"
}
