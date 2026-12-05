package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/grants"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/turn"
)

// The grant tools that ask for or revoke a permission declare EffectPermission, and the
// listing only reads.
func TestGrantToolsDeclarePermissionEffects(t *testing.T) {
	for _, tool := range (&toolScope{}).grantTools() {
		want := turn.EffectPermission
		if tool.Name() == listGrantsTool {
			want = turn.EffectNone
		}
		if got := tool.Spec().Effect; got != want {
			t.Errorf("%s effect = %v, want %v", tool.Name(), got, want)
		}
	}
}

// The grant tools are offered whenever the native dialog can show, whatever the words of the
// message (DA-130 as amended): no word list decides it.
func TestGrantToolsOfferedWhateverTheWords(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Sepolia, false, "")
	conv := newConversation(t, h)
	for text, want := range map[string]bool{"hello": true, "Give my landlord a monthly grant": true, "Pay Alice 2 USDC every day automatically for 7 days": true} {
		coord, screened, err := h.api.screenUserTurn(t.Context(), conv, 1, text, nil, nil, false)
		if err != nil {
			t.Fatal(err)
		}
		scope := toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: screened, seq: 1}
		cat, err := scope.catalog(t.Context())
		h.api.vaults.release(conv)
		if err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{listGrantsTool, requestGrantTool, revokeGrantTool} {
			if _, ok := cat.Lookup(name); ok != want {
				t.Errorf("%q: %s offered = %v, want %v", text, name, ok, want)
			}
		}
	}
}

// The grant tools and the two account tools are in the catalog of every turn, so a grant message
// adds nothing to it, and every tool schema is accepted by the model layer (DA-130 removed the
// fixed 30,000-byte ceiling).
func TestGrantTurnCatalogBudget(t *testing.T) {
	size := func(t *testing.T, chain core.ChainID, text string) (int, int, int) {
		h := newTestHarness(t)
		setupHarnessCleanupRuntime(t, h, chain, false, "")
		setSearchURL(t, h, "http://127.0.0.1:18080")
		conv := newConversation(t, h)
		var req model.Request
		h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
			func(r model.Request) (model.Outcome, error) { req = r; return replyStep("ok")(r) },
		}}
		sendAndWait(t, h, conv, text, "req-grant-budget")
		n, grantBytes := len(req.System), 0
		for _, tool := range req.Catalog {
			if err := model.CheckSchema(tool.Params); err != nil {
				t.Errorf("%s: schema the model layer refuses: %v", tool.Name, err)
			}
			b := len(tool.Name) + len(tool.Description) + len(tool.Params)
			n += b
			if tool.Name == listGrantsTool || tool.Name == requestGrantTool || tool.Name == revokeGrantTool || tool.Name == accountDelegationTool || tool.Name == accountUpgradeTool {
				grantBytes += b
			}
		}
		return n, len(req.Catalog), grantBytes
	}
	for _, chain := range []core.ChainID{core.Anvil, core.Sepolia} {
		base, baseTools, _ := size(t, chain, "hello")
		grant, grantTools, grantBytes := size(t, chain, "Give my landlord a monthly grant")
		if grantTools != baseTools || grant != base || grantBytes == 0 {
			t.Fatalf("chain %d: grant turn %d tools %d bytes, base %d tools %d bytes, grant tools %d bytes", chain, grantTools, grant, baseTools, base, grantBytes)
		}
		t.Logf("chain %d: grant turn %d bytes (grant tools %d)", chain, grant, grantBytes)
	}
}

// request_grant is refused after page text, and when its recipient or amount did not come
// from the user; a user-typed recipient and amount pass the policy.
func TestRequestGrantPolicyRefusesPageTextAndUntrustedFields(t *testing.T) {
	ctx := t.Context()
	h := grantFixture(t)
	payee := core.Address{0x34, 0x56}
	coord, text, err := h.api.screenUserTurn(ctx, newConversation(t, h), 1, "Let "+payee.Checksum()+" take 5 USDC every week", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	s := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeLocalStandard, coord, 1), screened: text, seq: 1, assets: []string{"ETH", "USDC"}}
	addr := regexp.MustCompile(`\[ADDR_[1-9][0-9]*\]`).FindString(text)
	amount := regexp.MustCompile(`\[AMT_[1-9][0-9]*\]`).FindString(text)
	if amount == "" {
		amount = "5"
	}
	if addr == "" {
		t.Fatalf("screened text %q has no [ADDR_N]", text)
	}
	external, err := coord.ScreenChainAddress(ctx, 1, core.Address{0x77})
	if err != nil {
		t.Fatal(err)
	}
	decide := func(recipient, amount string, flags turn.Flags) turn.Decision {
		args, _ := json.Marshal(requestGrantArgs{Recipient: recipient, Amount: amount, Asset: "USDC", Period: "week", DurationDays: 30})
		fields, err := s.extractRequestGrantFields(ctx, args)
		if err != nil {
			t.Fatal(err)
		}
		return turn.Decide(permissionSpec, fields, flags, turn.TurnUser, false)
	}
	if d := decide(addr, amount, turn.Flags{}); d.Answer != turn.Allow {
		t.Fatalf("user-typed grant = %+v, want allow", d)
	}
	if d := decide(addr, amount, turn.Flags{PageText: true}); d.Code != turn.CodePageTextInTurn {
		t.Fatalf("grant after page text = %+v", d)
	}
	if d := decide(external, amount, turn.Flags{}); d.Code != turn.CodeUntrustedPermission {
		t.Fatalf("grant to chain-read %s = %+v", external, d)
	}
	if d := decide(addr, "7", turn.Flags{}); d.Code != turn.CodeUntrustedPermission {
		t.Fatalf("grant with an amount the user did not type = %+v", d)
	}
}

// revoke_grant revokes the saved grant its id names, through the Go-owned revoke: one
// disableDelegation call of that grant, recorded as asked in chat. A grant saved after the
// listing does not move the id, and an id that is unknown or names two grants is refused.
func TestRevokeGrantToolRevokesTheGrantItsIDNames(t *testing.T) {
	ctx := t.Context()
	h := grantFixture(t)
	seedGrant(t, h, "grant-aa1", false, true, core.Address{0x34})
	target := seedGrant(t, h, "grant-bb1", false, true, core.Address{0x35})
	bridge := &grantBridge{}
	h.api.actionBridge = bridge
	quietCallTracker(h)
	s := &toolScope{api: h.api}
	// Saved after the model listed the grants; a list position could now name it instead.
	seedGrant(t, h, "grant-00new", false, true, core.Address{0x36})
	seedGrant(t, h, "grant-dd1", false, true, core.Address{0x37})
	seedGrant(t, h, "grant-dd2", false, true, core.Address{0x38})
	for _, ref := range []string{"nope", "", "grant-dd"} {
		args, _ := json.Marshal(map[string]string{"grant": ref})
		if _, err := s.revokeGrant(ctx, args); err == nil {
			t.Fatalf("grant id %q was accepted", ref)
		}
	}
	if _, err := s.revokeGrant(ctx, json.RawMessage(`{"grant":"grant-bb"}`)); err != nil {
		t.Fatal(err)
	}
	want, err := grants.BuildDisablePayload(target)
	if err != nil {
		t.Fatal(err)
	}
	if len(bridge.disables) != 1 || !bytes.Equal(bridge.disables[0].Data, want.Data) || bridge.disables[0].To != want.To.Checksum() {
		t.Fatalf("disables = %+v", bridge.disables)
	}
	if rows := callMandateRows(t, h.store); !strings.Contains(strings.Join(rows, "\n"), "You asked in chat to revoke the grant to") {
		t.Fatalf("mandate rows = %v", rows)
	}
}

// A declined dialog reads as the decline of the tool that opened it.
func TestGrantToolDeclineNamesItsTool(t *testing.T) {
	declined := NewError("approval_declined", "Wallet approval was not opened.")
	for want, err := range map[string]error{
		"The user declined the grant request.": grantToolError(declined, declinedRequest),
		"The user declined the revoke.":        grantToolError(declined, declinedRevoke),
	} {
		var d declinedError
		if !errors.As(err, &d) || d.message != want {
			t.Errorf("decline = %v, want %q", err, want)
		}
	}
	if r, ok := asRecoverable(grantToolError(NewError("grant_not_found", "x"), declinedRevoke)); !ok || r.Code != "grant_not_found" {
		t.Errorf("other API error = %+v, %v", r, ok)
	}
}

// chain_get_grants shows a hosted model each recipient as a handle and each amount as a
// reference, never the raw address or number.
func TestListGrantsHidesAddressesFromHostedModel(t *testing.T) {
	ctx := t.Context()
	h := grantFixture(t)
	payee := core.Address{0x34, 0x99}
	seedGrant(t, h, "grant-a", false, true, payee)
	coord, _, err := h.api.screenUserTurn(ctx, newConversation(t, h), 1, "Show my grants", nil, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	s := &toolScope{api: h.api, privacy: coord, out: newResultBuilder(thread.ModeHostedStrict, coord, 1), seq: 1}
	got, err := s.listGrants(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	lower := strings.ToLower(string(got))
	if strings.Contains(lower, strings.ToLower(payee.Checksum()[2:])) || strings.Contains(string(got), `"1 USDC"`) {
		t.Fatalf("listing leaks the address or amount: %s", got)
	}
	var out struct {
		Grants []struct {
			ID        string
			Recipient string
			Amount    string
			Period    string
		}
	}
	if err := json.Unmarshal(got, &out); err != nil || len(out.Grants) != 1 {
		t.Fatalf("listing = %s, %v", got, err)
	}
	g := out.Grants[0]
	if g.ID != "grant-a" || !strings.HasPrefix(g.Recipient, "[") || !strings.Contains(g.Amount, "[AMT_") || g.Period != "day" {
		t.Fatalf("grant = %+v", g)
	}
}

// request_grant unwraps a [PERSON_N] alias bound to a saved contact in hosted_strict mode,
// matching draft_transfer, and runs the Go-owned RequestGrant flow for that contact.
func TestRequestGrantResolvesAliasBoundContactInStrictMode(t *testing.T) {
	ctx := t.Context()
	f := newMandateFixture(t)
	f.h.api.walletBridge = availableBridge{}
	var seenDialog ConfirmRequest
	f.h.prompter.onConfirm = func(req ConfirmRequest) { seenDialog = req }

	payee := core.Address{0x44, 0x55}
	if _, err := f.h.api.AddContact(ctx, AddContactRequest{Label: "Alice", Address: payee.Checksum()}); err != nil {
		t.Fatal(err)
	}
	aliceID := contactID(t, f.h, "Alice")
	conv := newConversation(t, f.h)
	assets, err := allowedAssets()
	if err != nil {
		t.Fatal(err)
	}
	coord, err := thread.Open(ctx, f.h.store, conv, thread.Config{
		Mode:         thread.ModeHostedStrict,
		TypedAmounts: func(s string) []screen.TypedAmount { return screen.TypedAmounts(s, assets) },
	})
	if err != nil {
		t.Fatal(err)
	}
	screened, err := coord.ScreenNewUserTurn(ctx, 1, "Give Alice a daily grant of 5 USDC for 1 day", thread.UserTurn{Wallet: f.sender})
	if err != nil {
		t.Fatal(err)
	}
	contactRef, err := coord.RegisterTrustedContact(ctx, payee, aliceID, 1)
	if err != nil {
		t.Fatal(err)
	}
	amtHandle := regexp.MustCompile(`\[AMT_[1-9][0-9]*\]`).FindString(screened.Text)
	if amtHandle == "" {
		t.Fatalf("missing [AMT_N] handle in %q", screened.Text)
	}
	s := &toolScope{
		api:           f.h.api,
		privacy:       coord,
		out:           newResultBuilder(thread.ModeHostedStrict, coord, 1),
		screened:      "Give [PERSON_1] a daily grant of " + amtHandle + " USDC for 1 day",
		seq:           1,
		assets:        []string{"ETH", "USDC"},
		aliasBindings: map[string]aliasBinding{"[PERSON_1]": {Contact: contactRef}},
	}
	raw, err := json.Marshal(requestGrantArgs{
		Recipient:    " [PERSON_1] ",
		Amount:       amtHandle,
		Asset:        "USDC",
		Period:       "day",
		DurationDays: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	fields, err := s.extractRequestGrantFields(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	if d := turn.Decide(permissionSpec, fields, turn.Flags{}, turn.TurnUser, false); d.Answer != turn.Allow {
		t.Fatalf("policy decision for bound [PERSON_1] = %+v, want allow", d)
	}
	got, err := s.requestGrant(ctx, raw)
	if err != nil {
		t.Fatalf("requestGrant(bound [PERSON_1]) = %#v", err)
	}
	if !strings.Contains(string(got), `"awaiting_wallet_approval"`) {
		t.Fatalf("requestGrant result = %s", got)
	}
	if !strings.Contains(seenDialog.Detail, payee.Checksum()) {
		t.Fatalf("native dialog detail = %q, want recipient %s", seenDialog.Detail, payee.Checksum())
	}
}

func TestExtractRevokeGrantFieldsVerifiesSavedGrantProvenance(t *testing.T) {
	ctx := t.Context()
	h := grantFixture(t)
	seedGrant(t, h, "grant-u1", false, true, core.Address{0x34})
	seedGrant(t, h, "grant-dup1", false, true, core.Address{0x35})
	seedGrant(t, h, "grant-dup2", false, true, core.Address{0x36})
	s := &toolScope{api: h.api}

	// Unique saved grant id -> OriginSaved / AuthUser -> Allow.
	fields, err := s.extractRevokeGrantFields(ctx, json.RawMessage(`{"grant":"grant-u1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if d := turn.Decide(permissionSpec, fields, turn.Flags{}, turn.TurnUser, false); d.Answer != turn.Allow {
		t.Fatalf("unique saved grant decision = %+v, want Allow", d)
	}

	// Unknown, empty, or ambiguous prefix -> OriginModel / AuthUntrusted -> Deny(untrusted_permission).
	for _, raw := range []string{`{"grant":"no-such"}`, `{"grant":""}`, `{"grant":"grant-du"}`} {
		fields, err := s.extractRevokeGrantFields(ctx, json.RawMessage(raw))
		if err != nil {
			t.Fatal(err)
		}
		if d := turn.Decide(permissionSpec, fields, turn.Flags{}, turn.TurnUser, false); d.Answer != turn.Deny || d.Code != turn.CodeUntrustedPermission {
			t.Fatalf("%s decision = %+v, want Deny(%s)", raw, d, turn.CodeUntrustedPermission)
		}
	}
}

func TestGrantToolsRetainedOnFollowUpTurn(t *testing.T) {
	h := newTestHarness(t)
	setupHarnessCleanupRuntime(t, h, core.Anvil, false, "")
	conv := newConversation(t, h)
	var catalogs [][]model.Tool
	h.api.modelAdapter = &scriptedModel{steps: []func(model.Request) (model.Outcome, error){
		func(r model.Request) (model.Outcome, error) {
			catalogs = append(catalogs, r.Catalog)
			return replyStep("How many days should this allowance last?")(r)
		},
		func(r model.Request) (model.Outcome, error) {
			catalogs = append(catalogs, r.Catalog)
			return replyStep("ok")(r)
		},
	}}
	sendAndWait(t, h, conv, "Give my landlord a monthly allowance", "req-grant-t1")
	sendAndWait(t, h, conv, "30 days", "req-grant-t2")
	if len(catalogs) != 2 {
		t.Fatalf("saw %d catalogs, want 2", len(catalogs))
	}
	for turnIdx, cat := range catalogs {
		found := false
		for _, tool := range cat {
			if tool.Name == requestGrantTool {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("turn %d catalog missing %s", turnIdx+1, requestGrantTool)
		}
	}
}

func TestGrantToolErrorDoesNotLeakRawAPIMessage(t *testing.T) {
	secretAddr := "0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC"
	apiErr := NewError("delegate_unfunded", "Delegate "+secretAddr+" has 0 ETH on https://secret-rpc.example/key")
	r, ok := asRecoverable(grantToolError(apiErr, declinedRequest))
	if !ok || r.Code != "delegate_unfunded" {
		t.Fatalf("recoverable = %+v, %v", r, ok)
	}
	data, _ := r.Data.(string)
	if strings.Contains(data, secretAddr) || strings.Contains(data, "secret-rpc.example") {
		t.Fatalf("grantToolError leaked raw APIError.Message: %q", data)
	}
	unknown := NewError("internal_mystery", "raw leak "+secretAddr)
	r2, ok := asRecoverable(grantToolError(unknown, declinedRequest))
	if !ok || strings.Contains(r2.Data.(string), secretAddr) {
		t.Fatalf("unknown code leaked raw message: %+v", r2)
	}
}
