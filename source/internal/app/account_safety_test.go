package app

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/walletbridge"
)

func designatorCode(delegate core.Address) string {
	return "0xef0100" + hex.EncodeToString(delegate[:])
}

func TestUnknownDelegateWarns(t *testing.T) {
	delegator := registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)
	unknown := core.Address{0xba, 0xd0, 19: 0x01}
	for name, tc := range map[string]struct {
		code     string
		want     AccountSafetyView
		delegate core.Address
	}{
		"framework delegator": {designatorCode(delegator), AccountSafetyView{DelegateKnown: true, DelegateName: registry.EIP7702StatelessDeleGator, Warnings: []string{}}, delegator},
		"unknown delegate":    {designatorCode(unknown), AccountSafetyView{Warnings: []string{warnUnknownDelegate}}, unknown},
		"no code":             {"0x", AccountSafetyView{Warnings: []string{}}, core.Address{}},
		"contract account":    {"0x6080604052", AccountSafetyView{ContractCode: true, Warnings: []string{}}, core.Address{}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTestHarness(t)
			serveAccountWorld(t, h, &accountWorld{
				head: makeFreshTestHeaderJSON(t, 4_242, uint64(h.clock().Unix())-5),
				code: map[core.Address]string{accountOwner: tc.code},
			})
			got, err := h.api.GetAccountSafety(core.WithRef(t.Context(), "safety"), GetAccountSafetyRequest{})
			if err != nil {
				t.Fatal(err)
			}
			want := tc.want
			want.ChainID, want.Account, want.CheckedAtBlock = core.Anvil, accountOwner.Checksum(), 4_242
			if !tc.delegate.IsZero() {
				want.Delegate = tc.delegate.Checksum()
			}
			if got.ChainID != want.ChainID || got.Account != want.Account || got.CheckedAtBlock != want.CheckedAtBlock ||
				got.Delegate != want.Delegate || got.DelegateName != want.DelegateName || got.DelegateKnown != want.DelegateKnown ||
				got.ContractCode != want.ContractCode || !slices.Equal(got.Warnings, want.Warnings) {
				t.Fatalf("view = %+v\nwant %+v", got, want)
			}
		})
	}
}

func TestLookalikeSenderFlagged(t *testing.T) {
	h := newTestHarness(t)
	owner := core.Address{0x32, 0x10, 19: 0x55}
	contact := core.Address{0x5e, 0x11, 0x22, 19: 0x44}
	paid := core.Address{0x77, 0x01, 0x22, 19: 0x99}
	if err := h.store.AddContact(t.Context(), store.Contact{ID: "c1", Label: "Alice", LabelKey: "alice", Address: contact.Checksum(), ConfirmedAtMs: 1, CreatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	insertLedgerPayment(t, h, core.Anvil, owner, paid)
	like := func(a core.Address) core.Address { a[9] ^= 0x0f; return a }
	result := query.Result{Kind: query.KindActivity, Transactions: []query.Transaction{
		{Hash: "0x01", From: like(contact), To: owner, Asset: "USDC", Flags: []string{query.FlagZeroValue}},
		{Hash: "0x02", From: like(paid), To: owner, Asset: "ETH"},
		{Hash: "0x03", From: like(owner), To: owner, Asset: "ETH"},
		{Hash: "0x04", From: contact, To: owner, Asset: "ETH"},
		{Hash: "0x05", From: owner, To: like(contact), Asset: "ETH"},
		{Hash: "0x06", From: core.Address{0x99}, To: owner, Asset: "ETH"},
	}}
	if err := h.api.flagLookalikeSenders(t.Context(), core.Anvil, owner, &result); err != nil {
		t.Fatal(err)
	}
	want := [][]string{{query.FlagZeroValue, flagLookalikeSender}, {flagLookalikeSender}, {flagLookalikeSender}, nil, nil, nil}
	for i, tx := range result.Transactions {
		if !slices.Equal(tx.Flags, want[i]) {
			t.Errorf("%s flags = %v, want %v", tx.Hash, tx.Flags, want[i])
		}
	}
	// Another chain has no earlier recipients, so the ledger row does not count there.
	other := query.Result{Transactions: []query.Transaction{{Hash: "0x07", From: like(paid), To: owner}}}
	if err := h.api.flagLookalikeSenders(t.Context(), core.Sepolia, owner, &other); err != nil || other.Transactions[0].Flags != nil {
		t.Fatalf("Sepolia flags = %v, %v", other.Transactions[0].Flags, err)
	}

	// The model sees the flags at the end of the row.
	scope, _ := accountReadScope(t, &accountWorld{}, "show my activity")
	raw, err := scope.screenChainResult(t.Context(), query.Request{Kind: query.KindActivity}, query.Result{Transactions: result.Transactions[:1]})
	if err != nil {
		t.Fatal(err)
	}
	var out struct{ Transactions []string }
	if err := json.Unmarshal(raw, &out); err != nil || len(out.Transactions) != 1 ||
		!strings.HasSuffix(out.Transactions[0], "; flags: zero_value, lookalike_sender") {
		t.Fatalf("model rows = %s, %v", raw, err)
	}
}

func TestFirstRecipientWarning(t *testing.T) {
	payee := core.Address{0xab, 0xcd, 0x01}
	h, _ := newGroundingFixture(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		msgs := chatMessages(t, body)
		handle := vault.TrustedAddressHandleRe.FindString(msgs[len(msgs)-1])
		args := oneTransfer(handle, "1", "ETH", "")
		writeSSE(w, `{"tool":"`+draftTransferTool+`","args":`+string(args)+`}`)
	})
	done := sendAndWait(t, h, newConversation(t, h), "Send 1 ETH to "+payee.Checksum(), "first")
	if done.State != "proposed" {
		t.Fatalf("turn = %+v", done)
	}
	profile, err := h.store.GetRPCProfile(t.Context(), "grounding")
	if err != nil {
		t.Fatal(err)
	}
	warnings := func() []string {
		t.Helper()
		member, _, err := h.api.paymentMember(t.Context(), profile, turnDraft(t, h, done.TurnID))
		if err != nil {
			t.Fatal(err)
		}
		return member.Warnings
	}
	if got := warnings(); !slices.Equal(got, []string{warnFirstRecipient}) {
		t.Fatalf("new recipient warnings = %v", got)
	}
	view := toReviewView(reviewWithMemberWarnings(warnFirstRecipient))
	if !slices.Equal(view.WarningCodes, []string{warnFirstRecipient}) || view.Warnings[0] != safetyWarningText[warnFirstRecipient] {
		t.Fatalf("review view = %q, %q", view.Warnings, view.WarningCodes)
	}

	// A settled payment to another address on another chain does not count.
	insertLedgerPayment(t, h, core.Sepolia, core.Address{0x12}, payee)
	insertLedgerPayment(t, h, core.Anvil, core.Address{0x12}, core.Address{0x11, 0x22, 19: 0x33})
	if got := warnings(); !slices.Equal(got, []string{warnFirstRecipient}) {
		t.Fatalf("warnings with unrelated ledger rows = %v", got)
	}
	// A saved contact removes the warning.
	if err := h.store.AddContact(t.Context(), store.Contact{ID: "c1", Label: "Bob", LabelKey: "bob", Address: payee.Checksum(), ConfirmedAtMs: 1, CreatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	if got := warnings(); len(got) != 0 {
		t.Fatalf("contact warnings = %v", got)
	}
	if err := h.store.DeleteContact(t.Context(), "c1"); err != nil {
		t.Fatal(err)
	}
	// So does a settled earlier payment from this sender on this chain.
	insertLedgerPayment(t, h, core.Anvil, core.Address{0x12}, payee)
	if got := warnings(); len(got) != 0 {
		t.Fatalf("paid-before warnings = %v", got)
	}
}

// account_delegation reads the chain in the turn's scope and gives a fixed next step for
// each state: the wallet alone changes a delegation, and a check confirms it afterwards.
func TestAccountDelegationToolStates(t *testing.T) {
	delegator := registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)
	unknown := core.Address{0xba, 0xd0, 19: 0x01}
	for name, tc := range map[string]struct {
		code, action, state, next string
	}{
		"remove unknown":    {designatorCode(unknown), "remove", "unknown_contract", "switch it back to a standard account"},
		"remove delegator":  {designatorCode(delegator), "remove", "app_delegator", "Grants stop working"},
		"remove none":       {"0x", "remove", "none", "Nothing to remove"},
		"check warns":       {designatorCode(unknown), "check", "unknown_contract", "offer to remove it"},
		"check no delegate": {"0x", "check", "none", ""},
	} {
		t.Run(name, func(t *testing.T) {
			h := newTestHarness(t)
			serveAccountWorld(t, h, &accountWorld{
				head: makeFreshTestHeaderJSON(t, 4_242, uint64(h.clock().Unix())-5),
				code: map[core.Address]string{accountOwner: tc.code},
			})
			ctx := core.WithRef(t.Context(), "turn")
			coord, _, err := h.api.screenUserTurn(ctx, newConversation(t, h), 1, "check my delegation", nil, nil, false)
			if err != nil {
				t.Fatal(err)
			}
			scope := toolScope{api: h.api, wallet: accountOwner, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), seq: 1}
			raw, err := scope.accountDelegation(ctx, json.RawMessage(`{"action":"`+tc.action+`"}`))
			if err != nil {
				t.Fatal(err)
			}
			var out struct {
				Account    string `json:"account"`
				Delegation string `json:"delegation"`
				Delegate   string `json:"delegate_address"`
				Block      uint64 `json:"checked_at_block"`
				Next       string `json:"next"`
			}
			if err := json.Unmarshal(raw, &out); err != nil || out.Account != vault.MyWalletHandle || out.Delegation != tc.state || out.Block != 4_242 ||
				(tc.next == "" && out.Next != "") || !strings.Contains(out.Next, tc.next) {
				t.Fatalf("result %s, %v", raw, err)
			}
			// The pinned framework delegator is public and shown as is; any other delegate is a
			// handle that the screen shows as the full address.
			want := map[string]string{"none": "", "app_delegator": delegator.Checksum(), "unknown_contract": "["}[tc.state]
			if (want == "") != (out.Delegate == "") || !strings.HasPrefix(out.Delegate, want) {
				t.Fatalf("delegate %q for state %s", out.Delegate, tc.state)
			}
			if strings.Contains(strings.ToLower(string(raw)), strings.ToLower(unknown.Checksum()[2:])) {
				t.Fatalf("the result holds the delegate's address: %s", raw)
			}
		})
	}
}

// When the user switches wallet accounts between two messages of a chat, [MY_WALLET] stays
// the same handle, so the [Environment] block of that turn alone says the account changed.
func TestWalletSwitchIsToldToTheModel(t *testing.T) {
	h, conv := newPaymentHarness(t)
	envOf := func(text string) string {
		var env string
		h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
			func(req model.Request) (model.Outcome, error) {
				raw, _ := json.Marshal(req.History[len(req.History)-1])
				env = string(raw)
				return replyStep("ok")(req)
			},
		}}
		sendAndWait(t, h, conv, text, "req-"+strings.ReplaceAll(text, " ", "-"))
		return env
	}
	const switched = "switched to another account"
	if env := envOf("first"); strings.Contains(env, switched) {
		t.Fatalf("first turn says the account switched: %s", env)
	}
	reported := uint64(core.Anvil)
	if err := h.store.SetWalletState(t.Context(), store.WalletState{Source: store.WalletSourceBridge, Address: core.Address{0x77, 19: 0x01}, ReportedChainID: &reported, UpdatedAtMs: 200}); err != nil {
		t.Fatal(err)
	}
	if env := envOf("second"); !strings.Contains(env, switched) {
		t.Fatalf("the turn after a switch does not say so: %s", env)
	}
	if env := envOf("third"); strings.Contains(env, switched) {
		t.Fatalf("a later turn on the same account says it switched: %s", env)
	}
}

// account_upgrade sets up a delegation with no grant or payment: after the review dialog it
// opens the wallet on a batch of calls that move nothing, which makes the wallet offer the
// switch to a smart account. An account that is already delegated gets no wallet request.
func TestAccountUpgradeOpensTheWalletOnANoValueBatch(t *testing.T) {
	delegator := registry.FrameworkAddress(registry.EIP7702StatelessDeleGator)
	for name, code := range map[string]string{"none": "0x", "delegated": designatorCode(delegator)} {
		t.Run(name, func(t *testing.T) {
			h := newTestHarness(t)
			serveAccountWorld(t, h, &accountWorld{
				head: makeFreshTestHeaderJSON(t, 4_242, uint64(h.clock().Unix())-5),
				code: map[core.Address]string{accountOwner: code},
			})
			chain := uint64(core.Anvil)
			if err := h.store.SetWalletState(t.Context(), store.WalletState{Source: store.WalletSourceBridge, Address: accountOwner, ReportedChainID: &chain, UpdatedAtMs: 100}); err != nil {
				t.Fatal(err)
			}
			if _, err := h.api.SetWalletBrowser(t.Context(), SetWalletBrowserRequest{BundleID: "com.google.Chrome"}); err != nil {
				t.Fatal(err)
			}
			prompter := &mockPrompter{confirmAllow: true}
			bridge := &openingBridge{}
			h.api.prompter, h.api.actionBridge = prompter, bridge
			scope := toolScope{api: h.api, wallet: accountOwner}
			raw, err := scope.accountUpgrade(core.WithRef(t.Context(), "turn"), nil)
			if name == "delegated" {
				if rec, ok := asRecoverable(err); !ok || rec.Code != "already_delegated" || len(bridge.batches) != 0 || len(prompter.confirmReqs) != 0 {
					t.Fatalf("delegated account: %s, %v, %d batches", raw, err, len(bridge.batches))
				}
				return
			}
			if err != nil || !strings.Contains(string(raw), "awaiting_wallet_approval") || len(prompter.confirmReqs) != 1 || len(bridge.batches) != 1 {
				t.Fatalf("upgrade: %s, %v, %d dialogs, %d batches", raw, err, len(prompter.confirmReqs), len(bridge.batches))
			}
			// The fake bridge reuses operation IDs across tests: drop this one from the shared set.
			t.Cleanup(func() { budgetOperations.Delete(bridge.ops[0].OperationID) })
			if got := bridge.batches[0]; got.From != accountOwner.Checksum() || got.ChainID != core.Anvil || !reflect.DeepEqual(got.Calls, walletbridge.UpgradeCalls(accountOwner)) {
				t.Fatalf("batch = %+v", got)
			}
		})
	}
}
