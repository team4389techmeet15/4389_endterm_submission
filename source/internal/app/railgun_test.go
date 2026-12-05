package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/railgun"
	"accesslayer/internal/store"
)

func TestCreateRailgunWalletKeepsTheMnemonicNative(t *testing.T) {
	f := newRailgunFixture(t) // a bridge wallet on Sepolia
	ctx := context.Background()
	view, err := f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{})
	if err != nil || !view.Supported || view.Exists {
		t.Fatalf("before: %+v, %v", view, err)
	}
	view, err = f.h.api.CreateRailgunWallet(ctx, RailgunWalletRequest{})
	if err != nil || !view.Exists || !view.BackedUp {
		t.Fatalf("create: %+v, %v", view, err)
	}
	confirms := f.h.prompter.confirms()
	phrase := confirms[len(confirms)-1].Detail
	if railgun.ValidateMnemonic(phrase) != nil || len(strings.Fields(phrase)) != 12 {
		t.Fatalf("backup dialog did not show a valid phrase")
	}
	// The phrase is in the Keychain, referenced by the wallet row, and nowhere in SQLite.
	w, err := f.h.store.GetRailgunWallet(ctx, uint64(core.Sepolia), f.owner.Checksum())
	if err != nil {
		t.Fatal(err)
	}
	refs, err := f.h.store.ReferencedSecretRefs(ctx)
	if _, ok := refs[w.SecretRef]; err != nil || !ok {
		t.Fatal("the Railgun Keychain item is not protected from orphan cleanup")
	}
	keys, err := f.h.api.railgunKeys(ctx, core.Sepolia, f.owner)
	if err != nil {
		t.Fatal(err)
	}
	want, _ := railgun.DeriveKeys(phrase, 0)
	if keys != want {
		t.Fatal("derived keys differ from the phrase shown")
	}
	keys.Zero()
	want.Zero()
	if _, err := f.h.api.CreateRailgunWallet(ctx, RailgunWalletRequest{}); err == nil {
		t.Fatal("a second wallet was created")
	}
	view, _ = f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{})
	if view.ZkAddress != "" {
		t.Fatal("zk address set before the engine reported it")
	}
	if err := f.h.store.SetRailgunAddress(ctx, uint64(core.Sepolia), f.owner.Checksum(), "not-an-address"); err == nil {
		t.Fatal("store accepted a malformed 0zk address")
	}
}

func TestCreateRailgunWalletDeclinedOrOffSepolia(t *testing.T) {
	f := newRailgunFixture(t)
	f.h.prompter.confirmAllow = false
	if _, err := f.h.api.CreateRailgunWallet(context.Background(), RailgunWalletRequest{}); err == nil {
		t.Fatal("declined creation succeeded")
	}
	if _, err := f.h.store.GetRailgunWallet(context.Background(), uint64(core.Sepolia), f.owner.Checksum()); err != store.ErrNotFound {
		t.Fatalf("declined creation left a row: %v", err)
	}
}

func TestRailgunPhraseDialogIsSensitiveAndReshowable(t *testing.T) {
	f := newRailgunFixture(t)
	ctx := context.Background()
	// The mock reads its answer before the hook runs, so flipping it on the create
	// dialog answers "Later" on the backup dialog that follows.
	f.h.prompter.onConfirm = func(req ConfirmRequest) {
		if req.Title == "Create a Railgun private wallet?" {
			f.h.prompter.mu.Lock()
			f.h.prompter.confirmAllow = false
			f.h.prompter.mu.Unlock()
		}
	}
	view, err := f.h.api.CreateRailgunWallet(ctx, RailgunWalletRequest{})
	if err != nil || !view.Exists || view.BackedUp {
		t.Fatalf("create with Later: %+v, %v", view, err)
	}
	confirms := f.h.prompter.confirms()
	first := confirms[len(confirms)-1]
	if !first.Sensitive || railgun.ValidateMnemonic(first.Detail) != nil {
		t.Fatal("the phrase dialog is not marked Sensitive")
	}
	for _, c := range confirms[:len(confirms)-1] {
		if strings.Contains(c.Detail, first.Detail) || strings.Contains(c.Message, first.Detail) {
			t.Fatal("the phrase appeared in a non-sensitive dialog")
		}
	}
	f.h.prompter.onConfirm = nil
	f.h.prompter.confirmAllow = true
	view, err = f.h.api.ShowRailgunRecoveryPhrase(ctx, RailgunWalletRequest{})
	if err != nil || !view.BackedUp {
		t.Fatalf("reshow: %+v, %v", view, err)
	}
	if again := f.h.prompter.lastConfirm(); !again.Sensitive || again.Detail != first.Detail {
		t.Fatal("reshow showed a different phrase")
	}
	// The phrase is in no SQLite file.
	dir := f.h.store.Locker().CanonicalDir()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err == nil && strings.Contains(string(b), first.Detail) {
			t.Fatalf("phrase found in %s", e.Name())
		}
	}
}

func TestConcurrentRailgunCreateKeepsTheFirstPhrase(t *testing.T) {
	f := newRailgunFixture(t)
	ctx := context.Background()
	var second RailgunWalletView
	var secondErr error
	ran := false
	// While the first call waits on its first dialog, a second call creates the wallet.
	f.h.prompter.onConfirm = func(req ConfirmRequest) {
		if ran || req.Title != "Create a Railgun private wallet?" {
			return
		}
		ran = true
		f.h.prompter.onConfirm = nil
		second, secondErr = f.h.api.CreateRailgunWallet(ctx, RailgunWalletRequest{})
	}
	if _, err := f.h.api.CreateRailgunWallet(ctx, RailgunWalletRequest{}); err == nil {
		t.Fatal("the overlapping create succeeded")
	}
	if secondErr != nil || !second.Exists {
		t.Fatalf("second: %+v, %v", second, secondErr)
	}
	shown := ""
	for _, c := range f.h.prompter.confirms() {
		if c.Sensitive {
			shown = c.Detail
		}
	}
	keys, err := f.h.api.railgunKeys(ctx, core.Sepolia, f.owner)
	if err != nil {
		t.Fatalf("the surviving wallet lost its Keychain phrase: %v", err)
	}
	want, _ := railgun.DeriveKeys(shown, 0)
	if keys != want {
		t.Fatal("Keychain phrase differs from the phrase shown")
	}
}

func TestSendChatMasksZkAddressesAndStoresTheHandle(t *testing.T) {
	h := newTestHarness(t)
	ctx := context.Background()
	const zk = "0zk1qyk9nn28x0u3rwn5pknglda68wrn7gw6anjw8gg94mcj6eq5u48t7unpd9kx0h6c5ama02nutwtcqc979wnce0qwly4y7w4rls5cq040g7z8eagshxrw5m5vcdk"
	var mu sync.Mutex
	var wire string
	llama := newFakeLlama(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		mu.Lock()
		wire += body
		mu.Unlock()
		writeSSE(w, `{"tool":"reply","args":{"text":"OK [ZK_ADDR_1]"}}`)
	})
	activateLoopbackModel(t, h, llama.srv)
	conv := newConversation(t, h)
	resp, err := h.api.SendChat(ctx, SendChatRequest{ConversationID: conv, Text: "what is " + zk + "?"})
	if err != nil {
		t.Fatal(err)
	}
	done := waitNotice(t, h.notifier, func(n Notice) bool {
		d, ok := n.Payload.(ChatDoneNotice)
		return ok && d.TurnID == resp.TurnID
	}).Payload.(ChatDoneNotice)
	mu.Lock()
	defer mu.Unlock()
	if done.HistoryWriteFailed || strings.Contains(wire, zk) || !strings.Contains(wire, "[ZK_ADDR_1]") {
		t.Fatalf("done %+v, wire has address=%v", done, strings.Contains(wire, zk))
	}
	// The local screen shows the typed 0zk address in place of its handle (reveal.go).
	view, err := h.api.GetConversation(ctx, GetConversationRequest{ConversationID: conv})
	if err != nil || len(view.Messages) != 2 || !strings.Contains(view.Messages[1].Text, "OK "+zk) || strings.Contains(view.Messages[1].Text, "[ZK_ADDR_1]") {
		t.Fatalf("messages = %+v, %v", view.Messages, err)
	}
}

// newRailgunFixture is a bridge wallet on Sepolia with Railgun private payments turned on.
func newRailgunFixture(t *testing.T) x402Fixture {
	t.Helper()
	f := newX402Fixture(t)
	if err := f.h.store.SetRailgunEnabled(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	return f
}

// Railgun is opt-in: off, nothing but the switch works and no engine runs; turning it
// on asks natively; turning it off stops the engine and keeps the wallet.
func TestRailgunIsOptIn(t *testing.T) {
	f := newX402Fixture(t)
	ctx := context.Background()
	view, err := f.h.api.GetRailgunWallet(ctx, RailgunWalletRequest{})
	if err != nil || view.Enabled || !view.Supported || view.Exists {
		t.Fatalf("default view: %+v %v", view, err)
	}
	for name, call := range map[string]func() error{
		"create": func() error { _, err := f.h.api.CreateRailgunWallet(ctx, RailgunWalletRequest{}); return err },
		"sync":   func() error { _, err := f.h.api.RailgunSync(ctx, RailgunWalletRequest{}); return err },
		"shield": func() error {
			_, err := f.h.api.RailgunShield(ctx, RailgunAmountRequest{Asset: "ETH", Amount: "0.01"})
			return err
		},
	} {
		var apiErr *APIError
		if err := call(); !errors.As(err, &apiErr) || apiErr.Code != "railgun_disabled" {
			t.Errorf("%s while off: %v", name, err)
		}
	}
	if err := f.h.api.ensureRailgunEngine(ctx); err == nil {
		t.Fatal("engine allowed while off")
	}

	f.h.prompter.confirmAllow = false
	if _, err := f.h.api.SetRailgunEnabled(ctx, RailgunEnabledRequest{Enabled: true}); err == nil {
		t.Fatal("turned on without consent")
	}
	f.h.prompter.confirmAllow = true
	view, err = f.h.api.SetRailgunEnabled(ctx, RailgunEnabledRequest{Enabled: true})
	if err != nil || !view.Enabled {
		t.Fatalf("turn on: %+v %v", view, err)
	}
	if c := f.h.prompter.lastConfirm(); !strings.Contains(c.Title, "private payments") {
		t.Fatalf("consent dialog: %+v", c)
	}
	if _, err := f.h.api.CreateRailgunWallet(ctx, RailgunWalletRequest{}); err != nil {
		t.Fatal(err)
	}
	confirms := len(f.h.prompter.confirms())
	view, err = f.h.api.SetRailgunEnabled(ctx, RailgunEnabledRequest{Enabled: false})
	if err != nil || view.Enabled || len(f.h.prompter.confirms()) != confirms {
		t.Fatalf("turn off: %+v %v (turning off must not ask)", view, err)
	}
	if _, err := f.h.store.GetRailgunWallet(ctx, uint64(core.Sepolia), f.owner.Checksum()); err != nil {
		t.Fatalf("wallet removed when turned off: %v", err)
	}
}
