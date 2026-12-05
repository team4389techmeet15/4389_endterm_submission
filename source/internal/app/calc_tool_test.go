package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"accesslayer/internal/chain/query"
	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/screen"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

var calcAmtRe = regexp.MustCompile(`\[AMT_[1-9][0-9]*\]`)

func newCalcScope(t *testing.T, mode thread.PrivacyMode, text string) (*toolScope, *testHarness, string, string) {
	t.Helper()
	ctx := t.Context()
	h := newTestHarness(t)
	s := bindingScope(t, h, strings.Replace(text, "%s", otherAddr.Checksum(), 1))
	s.out = newResultBuilder(mode, s.privacy, s.seq)
	assets, err := allowedAssets()
	if err != nil {
		t.Fatal(err)
	}
	modelText := s.screened
	s.screened = s.privacy.ExactText(modelText)
	s.typedAmounts = typedAmountsIn(s.privacy, modelText, s.screened, assets)
	cat, err := s.catalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := cat.Lookup(calcEvalTool); !ok {
		t.Fatalf("catalog missing %s in mode %s", calcEvalTool, mode)
	}
	// Seed chain_read balances: 81.5 USDC and 2 ETH.
	got, err := s.screenChainResult(ctx, query.Request{Kind: query.KindBalance, Account: core.Address{0x12}}, query.Result{Balances: []query.Balance{
		{Asset: "USDC", Units: core.UnitsFromUint64(81_500_000), Decimals: 6},
		{Asset: "ETH", Units: core.UnitsFromUint64(2_000_000_000_000_000_000), Decimals: 18},
	}})
	if err != nil {
		t.Fatal(err)
	}
	var usdcRef, ethRef string
	if mode.MasksAmounts() {
		var out struct{ Balances []string }
		if err := json.Unmarshal(got, &out); err != nil || len(out.Balances) != 2 {
			t.Fatalf("balances = %s, %v", got, err)
		}
		if strings.Contains(out.Balances[0], "80") || strings.Contains(out.Balances[0], "~") {
			t.Fatalf("masked balance leaked digits: %q", out.Balances[0])
		}
		usdcRef = calcAmtRe.FindString(out.Balances[0])
		ethRef = calcAmtRe.FindString(out.Balances[1])
	} else {
		refs, err := s.privacy.RegisterAmountsWithMeta(ctx, s.seq, []thread.ChainAmountItem{
			{Display: "81.5 USDC", Meta: vault.AmountMeta{Asset: "USDC", Decimals: 6, BaseUnits: "81500000", Origin: "chain_read"}},
			{Display: "2 ETH", Meta: vault.AmountMeta{Asset: "ETH", Decimals: 18, BaseUnits: "2000000000000000000", Origin: "chain_read"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		usdcRef, ethRef = refs[0], refs[1]
	}
	s.turnID = "turn_calc_1"
	startTestTurn(t, h, s.privacy.ConversationID(), s.turnID, s.screened)
	return s, h, usdcRef, ethRef
}

func execCalc(t *testing.T, s *toolScope, steps ...map[string]any) (turn.Result, map[string]any) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"steps": steps})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.calcTool().Exec(t.Context(), model.Call{Name: calcEvalTool, Args: raw})
	if err != nil {
		t.Fatalf("calcTool hard stop: %v", err)
	}
	if res.Status != turn.StatusOK {
		return res, nil
	}
	var out struct {
		Results map[string]any `json:"results"`
	}
	if err := json.Unmarshal(res.Data, &out); err != nil {
		t.Fatalf("decode calc result: %v (%s)", err, res.Data)
	}
	return res, out.Results
}

func TestCalcEvalStrictModesMaskDigitsAndPreserveLineageAcrossTurnsForTransferAndSwap(t *testing.T) {
	for _, mode := range []thread.PrivacyMode{thread.ModeHostedStrict, thread.ModeLocalStrict} {
		t.Run(string(mode), func(t *testing.T) {
			s, h, usdcRef, ethRef := newCalcScope(t, mode, "Send half of my balance to %s")
			res, results := execCalc(t, s,
				map[string]any{"id": "half_usdc", "scale": map[string]string{"of": usdcRef, "by": "0.5"}},
				map[string]any{"id": "half_eth", "scale": map[string]string{"of": ethRef, "by": "0.5"}},
			)
			if res.Status != turn.StatusOK {
				t.Fatalf("calc status = %+v", res)
			}
			halfUSDC := results["half_usdc"].(string)
			halfETH := results["half_eth"].(string)
			if !calcAmtRe.MatchString(halfUSDC) || strings.Contains(halfUSDC, "40.75") {
				t.Fatalf("strict calc leaked digits: %q", halfUSDC)
			}
			if !calcAmtRe.MatchString(halfETH) || strings.Contains(halfETH, "ETH") {
				t.Fatalf("strict calc leaked digits: %q", halfETH)
			}

			// Turn 2: fresh toolScope on the SAME conversation.
			s2 := &toolScope{
				api:        s.api,
				privacy:    s.privacy,
				out:        newResultBuilder(mode, s.privacy, s.seq+1),
				turnID:     "turn_calc_2",
				seq:        s.seq + 1,
				rpcProfile: s.rpcProfile,
				wallet:     s.wallet,
				hasWallet:  s.hasWallet,
			}
			startTestTurn(t, h, s.privacy.ConversationID(), s2.turnID, "okay send "+halfUSDC+" to [ADDR_1]")
			addrHandle := ""
			for _, e := range s.privacy.Snapshot().Entries {
				if e.Kind == "address" {
					addrHandle = e.Handle
					break
				}
			}
			if addrHandle == "" {
				t.Fatal("missing recipient handle")
			}

			rawTransfer := oneTransfer(addrHandle, halfUSDC, "USDC", "")
			simRaw, err := s2.draftTransfer(t.Context(), rawTransfer)
			if err != nil {
				t.Fatalf("Turn 2 draftTransfer failed: %v", err)
			}
			// Model-facing simulation output must NEVER leak exact balance digits from lineage warnings.
			if mode.MasksAmounts() {
				if strings.Contains(string(simRaw), "81.5") || strings.Contains(string(simRaw), "40.75") || strings.Contains(string(simRaw), "Calculated amount") {
					t.Fatalf("masked draftTransfer output leaked lineage digits: %s", simRaw)
				}
				if !strings.Contains(string(simRaw), `"derived_amount"`) {
					t.Fatalf("draftTransfer output missing derived_amount code: %s", simRaw)
				}
			}
			// Derived handle must remain TrustDerived (never upgraded to TrustTrusted by draftNote or loadDialog).
			if e, ok := s.privacy.Entry(halfUSDC); !ok || e.TrustClass != vault.TrustDerived {
				t.Fatalf("halfUSDC entry after draftTransfer = %+v, want TrustDerived", e)
			}
			if err := s2.loadDialog(t.Context(), s.privacy.ConversationID()); err != nil {
				t.Fatal(err)
			}
			if e, ok := s.privacy.Entry(halfUSDC); !ok || e.TrustClass != vault.TrustDerived {
				t.Fatalf("halfUSDC entry after loadDialog = %+v, want TrustDerived", e)
			}
			if err := h.store.FinishTurn(t.Context(), store.TurnFinish{TurnID: s2.turnID, State: store.TurnProposed, Status: store.StatusComplete, NowMs: 2}); err != nil {
				t.Fatal(err)
			}
			draftID, err := h.store.DraftIDForTurn(t.Context(), s2.turnID)
			if err != nil {
				t.Fatal(err)
			}
			d2, err := h.api.loadDraft(t.Context(), draftID)
			if err != nil || len(d2.Calls) != 1 {
				t.Fatalf("loadDraft(%s) = %+v, %v", draftID, d2, err)
			}
			action := d2.Calls[0]
			if action.Proposal.Amount != "40.75" || action.Proposal.Asset != "USDC" {
				t.Fatalf("transfer proposal = %+v, want 40.75 USDC", action.Proposal)
			}
			if len(action.Proposal.Warnings) == 0 || !strings.Contains(action.Proposal.Warnings[0], "40.75 USDC") || !strings.Contains(action.Proposal.Warnings[0], "0.5") {
				t.Fatalf("transfer missing cross-turn lineage warning: %+v", action.Proposal.Warnings)
			}

			// Turn 3: Swap draft with halfETH (1 ETH) ALSO gets exact 1 ETH AND lineage!
			s3 := &toolScope{
				api:        s.api,
				privacy:    s.privacy,
				out:        newResultBuilder(mode, s.privacy, s.seq+2),
				turnID:     "turn_calc_3",
				seq:        s.seq + 2,
				rpcProfile: s.rpcProfile,
				wallet:     s.wallet,
				hasWallet:  s.hasWallet,
			}
			startTestTurn(t, h, s.privacy.ConversationID(), s3.turnID, "swap "+halfETH+" ETH for USDC")
			rawSwap, _ := json.Marshal(map[string]string{"sell_asset": "ETH", "buy_asset": "USDC", "amount": halfETH})
			swapSimRaw, err := s3.draftSwap(t.Context(), rawSwap)
			if err != nil {
				t.Fatalf("Turn 3 draftSwap failed: %v", err)
			}
			if mode.MasksAmounts() && (strings.Contains(string(swapSimRaw), "2 ETH") || strings.Contains(string(swapSimRaw), "Calculated amount")) {
				t.Fatalf("masked draftSwap output leaked lineage digits: %s", swapSimRaw)
			}
			if err := h.store.FinishTurn(t.Context(), store.TurnFinish{TurnID: s3.turnID, State: store.TurnProposed, Status: store.StatusComplete, NowMs: 3}); err != nil {
				t.Fatal(err)
			}
			swapDraftID, err := h.store.DraftIDForTurn(t.Context(), s3.turnID)
			if err != nil {
				t.Fatal(err)
			}
			d3, err := h.api.loadDraft(t.Context(), swapDraftID)
			if err != nil || len(d3.Calls) != 1 {
				t.Fatalf("loadDraft(%s) = %+v, %v", swapDraftID, d3, err)
			}
			swapAction := d3.Calls[0]
			if swapAction.Proposal.Amount != "1" || swapAction.Proposal.Asset != "ETH" {
				t.Fatalf("swap proposal = %+v, want 1 ETH", swapAction.Proposal)
			}
			if len(swapAction.Proposal.Warnings) == 0 || !strings.Contains(swapAction.Proposal.Warnings[0], "1 ETH") || !strings.Contains(swapAction.Proposal.Warnings[0], "0.5") {
				t.Fatalf("swap missing cross-turn lineage warning: %+v", swapAction.Proposal.Warnings)
			}
		})
	}
}

func TestCalcEvalAvailableInLocalModeAndReturnsExactWithHandle(t *testing.T) {
	s, _, usdcRef, _ := newCalcScope(t, thread.ModeLocalStandard, "Split my balance in three")
	res, results := execCalc(t, s,
		map[string]any{"id": "third", "divide": map[string]string{"of": usdcRef, "by": "3"}},
	)
	if res.Status != turn.StatusOK {
		t.Fatalf("local calc failed: %+v", res)
	}
	got := results["third"].(string)
	if !strings.Contains(got, "27.166666 USDC") || !calcAmtRe.MatchString(got) {
		t.Fatalf("local calc output = %q, want exact amount + handle", got)
	}
}

func TestUnifiedSQLiteProbeCapBlocksZeroUnderflowOracleAcrossTurnsAndRestart(t *testing.T) {
	s, h, usdcRef, _ := newCalcScope(t, thread.ModeHostedStrict, "Send 100 USDC to %s")
	addrHandle := ""
	for _, e := range s.privacy.Snapshot().Entries {
		if e.Kind == "address" {
			addrHandle = e.Handle
		}
	}
	typed100, err := s.privacy.RegisterTypedAmount(t.Context(), s.seq, "100")
	if err != nil {
		t.Fatal(err)
	}
	if addrHandle == "" || typed100 == "" {
		t.Fatalf("missing handles: addr=%q typed100=%q", addrHandle, typed100)
	}

	// Subtract 100 USDC from 81.5 USDC -> constant-shape hidden 0 handle (0 probes charged yet).
	res, results := execCalc(t, s,
		map[string]any{"id": "under", "subtract": map[string]string{"from": usdcRef, "minus": typed100}},
	)
	if res.Status != turn.StatusOK {
		t.Fatalf("subtract underflow failed: %+v", res)
	}
	zeroHandle := results["under"].(string)

	// Attempting to probe the hidden-0 handle via draftTransfer MUST consume the unified SQLite
	// probe_budget BEFORE returning invalid_amount!
	// A repeat of the same try tells nothing new, so it is free (IP6).
	rawPropose := oneTransfer(addrHandle, zeroHandle, "USDC", "")
	for i := 0; i < 2; i++ {
		_, err := s.draftTransfer(t.Context(), rawPropose)
		var rec turn.RecoverableError
		if err == nil || !errorsAs(err, &rec) || rec.Code != "invalid_amount" || probesCharged(t, h.store) != 1 {
			t.Fatalf("probe %d: err = %v, %d charged, want invalid_amount and 1", i+1, err, probesCharged(t, h.store))
		}
	}
	// Every sensitive compare is a new try and counts.
	for i := 1; i < probeLimit; i++ {
		if res, _ := execCalc(t, s, map[string]any{"id": fmt.Sprintf("c%d", i), "compare": map[string]string{"lhs": usdcRef, "op": "gt", "rhs": typed100}}); res.Status != turn.StatusOK {
			t.Fatalf("compare %d = %+v", i, res)
		}
	}
	// Next new try via draftTransfer OR via compare in calc_eval MUST hit probe_limit!
	_, err = s.draftTransfer(t.Context(), oneTransfer(addrHandle, zeroHandle, "USDC", "USD"))
	var tf toolFailure
	if err == nil || !errors.As(err, &tf) || tf.code != failProbeLimit.code {
		t.Fatalf("after cap propose err = %v, want probe_limit", err)
	}
	cmpRes, _ := execCalc(t, s,
		map[string]any{"id": "c1", "compare": map[string]string{"lhs": usdcRef, "op": "gt", "rhs": typed100}},
	)
	if cmpRes.Status != turn.StatusError || cmpRes.Code != failProbeLimit.code {
		t.Fatalf("after cap compare = %+v, want probe_limit", cmpRes)
	}

	// Fresh API over the same SQLite store (simulated restart) enforces the same persisted cap.
	freshBuilder := newResultBuilder(thread.ModeHostedStrict, s.privacy, s.seq+5)
	if err := freshBuilder.chargeCalcProbe(t.Context(), h.store); !errors.As(err, &tf) || tf.code != failProbeLimit.code {
		t.Fatalf("after restart chargeCalcProbe = %v, want probe_limit", err)
	}
}

func TestCalcEvalStrictRejectsUntypedPlainNumberAndSpecHasNoEgress(t *testing.T) {
	s, _, usdcRef, _ := newCalcScope(t, thread.ModeHostedStrict, "Check my balance")
	if spec := s.calcTool().Spec(); spec.Egress != turn.EgressNone || spec.Effect != turn.EffectNone || spec.Reads != turn.ReadsPrivate {
		t.Fatalf("unexpected calcTool Spec: %+v", spec)
	}
	res, _ := execCalc(t, s,
		map[string]any{"id": "c1", "compare": map[string]string{"lhs": usdcRef, "op": "gt", "rhs": "50"}},
	)
	if res.Status != turn.StatusError || res.Code != "amount_not_typed" {
		t.Fatalf("untyped number in strict mode = %+v, want amount_not_typed", res)
	}
}

func TestDefiNumberChargesProbeBudgetForDerivedAndChainReadHandles(t *testing.T) {
	ctx := t.Context()

	// In hosted_strict, resolving TrustDerived (calc_eval) or TrustExternal (chain_read)
	// handles through defiNumber/needNumber consumes the unified probe_budget and stops at probeLimit.
	s, _, usdcRef, _ := newCalcScope(t, thread.ModeHostedStrict, "Quote 50 USDC on the pool")
	typed50, err := s.privacy.RegisterTypedAmount(ctx, s.seq, "50")
	if err != nil {
		t.Fatal(err)
	}
	res, results := execCalc(t, s,
		map[string]any{"id": "half", "divide": map[string]string{"of": usdcRef, "by": "2"}},
	)
	if res.Status != turn.StatusOK {
		t.Fatalf("divide failed: %+v", res)
	}
	derived := results["half"].(string)

	// User-typed TrustTrusted handle never burns probe budget across repeated quotes.
	for i := 0; i < probeLimit+2; i++ {
		if v, err := s.needNumber(ctx, typed50, "amount"); err != nil || v != "50" {
			t.Fatalf("trusted quote %d: v=%q err=%v", i+1, v, err)
		}
	}

	// External chain_read handle is already rejected by defiNumber (ErrExternalAmount -> amount_not_typed).
	_, err = s.needNumber(ctx, usdcRef, "amount")
	var rec turn.RecoverableError
	if err == nil || !errorsAs(err, &rec) || rec.Code != "amount_not_typed" {
		t.Fatalf("chain_read handle: err = %v, want amount_not_typed", err)
	}

	// Derived calc_eval handles consume probe_budget (probeLimit = 5) and hit probe_limit on attempt 6.
	for i := 0; i < probeLimit; i++ {
		if _, err := s.needNumber(ctx, derived, "amount"); err != nil {
			t.Fatalf("probe %d (%s): unexpected err %v", i+1, derived, err)
		}
	}
	_, err = s.needNumber(ctx, derived, "amount")
	var tf toolFailure
	if err == nil || !errors.As(err, &tf) || tf.code != failProbeLimit.code {
		t.Fatalf("probe %d: err = %v, want probe_limit", probeLimit+1, err)
	}

	// Unmasked local_standard mode does not charge probe_budget on derived handles.
	sLocal, _, usdcLocal, _ := newCalcScope(t, thread.ModeLocalStandard, "Quote half my USDC")
	resLocal, resultsLocal := execCalc(t, sLocal,
		map[string]any{"id": "half", "divide": map[string]string{"of": usdcLocal, "by": "2"}},
	)
	if resLocal.Status != turn.StatusOK {
		t.Fatalf("local divide failed: %+v", resLocal)
	}
	localDerived := calcAmtRe.FindString(resultsLocal["half"].(string))
	for i := 0; i < probeLimit+2; i++ {
		if _, err := sLocal.needNumber(ctx, localDerived, "amount"); err != nil {
			t.Fatalf("local_standard quote %d: err=%v", i+1, err)
		}
	}
}

// VHA-005: calc_eval preserves TypedFiat and cross-turn TypedAssets metadata on both
// [AMT_N] handles and unmasked plain decimals, refusing $50 -> ETH and cross-turn
// USDC -> ETH unit laundering.
func TestCalcEvalEnforcesTypedFiatAndCrossTurnAssetBindings(t *testing.T) {
	ctx := t.Context()
	assets, err := allowedAssets()
	if err != nil {
		t.Fatal(err)
	}
	openScreenedCalc := func(t *testing.T, mode thread.PrivacyMode, userText string) (*toolScope, string, string) {
		t.Helper()
		h := newTestHarness(t)
		conv := newConversation(t, h)
		wallet := core.Address{0x12}
		coord, err := thread.Open(ctx, h.store, conv, thread.Config{
			Mode:         mode,
			TypedAmounts: func(s string) []screen.TypedAmount { return screen.TypedAmounts(s, assets) },
		})
		if err != nil {
			t.Fatal(err)
		}
		screened, err := coord.ScreenNewUserTurn(ctx, 1, userText, thread.UserTurn{Wallet: wallet})
		if err != nil {
			t.Fatal(err)
		}
		s := &toolScope{
			api:          h.api,
			privacy:      coord,
			out:          newResultBuilder(mode, coord, 1),
			screened:     coord.ExactText(screened.Text),
			typedAmounts: typedAmountsIn(coord, screened.Text, coord.ExactText(screened.Text), assets),
			turnID:       "turn_vha005_1",
			seq:          1,
			rpcProfile:   store.RPCProfile{ChainID: core.Sepolia},
			wallet:       wallet,
			hasWallet:    true,
		}
		refs, err := coord.RegisterAmountsWithMeta(ctx, 1, []thread.ChainAmountItem{
			{Display: "81.5 USDC", Meta: vault.AmountMeta{Asset: "USDC", Decimals: 6, BaseUnits: "81500000", Origin: "chain_read"}},
			{Display: "2 ETH", Meta: vault.AmountMeta{Asset: "ETH", Decimals: 18, BaseUnits: "2000000000000000000", Origin: "chain_read"}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return s, refs[0], refs[1]
	}

	t.Run("hosted_strict_fiat_to_eth_rejected", func(t *testing.T) {
		s, _, ethRef := openScreenedCalc(t, thread.ModeHostedStrict, "Split $50 of ETH evenly between friends")
		var amt50 string
		for _, e := range s.privacy.Snapshot().Entries {
			if e.Kind == vault.KindAmount && e.CanonicalValue == "50" && e.TrustClass == vault.TrustTrusted {
				amt50 = e.Handle
			}
		}
		if amt50 == "" {
			t.Fatalf("missing typed $50 handle in snapshot: %+v", s.privacy.Snapshot().Entries)
		}
		// Binding $50 to ETH via choose(..., asset="ETH") must fail with currency_unit_mismatch.
		res, _ := execCalc(t, s,
			map[string]any{"id": "c", "compare": map[string]string{"lhs": ethRef, "op": "gt", "rhs": ethRef}},
			map[string]any{"id": "pick", "choose": map[string]any{"cases": []map[string]string{{"when": "c", "then": amt50}}, "else": amt50, "asset": "ETH"}},
		)
		if res.Status != turn.StatusError || res.Code != "currency_unit_mismatch" {
			t.Fatalf("choose($50, asset=ETH) = %+v, want currency_unit_mismatch", res)
		}
		// Subtracting $50 from an ETH balance must also fail with currency_unit_mismatch.
		res2, _ := execCalc(t, s,
			map[string]any{"id": "rem", "subtract": map[string]string{"from": ethRef, "minus": amt50}},
		)
		if res2.Status != turn.StatusError || res2.Code != "currency_unit_mismatch" {
			t.Fatalf("subtract(eth_bal, $50) = %+v, want currency_unit_mismatch", res2)
		}
		// USD-pegged asset (USDC) remains allowed for $50.
		resOK, _ := execCalc(t, s,
			map[string]any{"id": "c", "compare": map[string]string{"lhs": ethRef, "op": "gt", "rhs": ethRef}},
			map[string]any{"id": "pick_usdc", "choose": map[string]any{"cases": []map[string]string{{"when": "c", "then": amt50}}, "else": amt50, "asset": "USDC"}},
		)
		if resOK.Status != turn.StatusOK {
			t.Fatalf("choose($50, asset=USDC) = %+v, want ok", resOK)
		}
	})

	t.Run("hosted_strict_prior_turn_typed_asset_enforced", func(t *testing.T) {
		s1, _, ethRef := openScreenedCalc(t, thread.ModeHostedStrict, "I want to move 100 USDC later")
		var amt100 string
		for _, e := range s1.privacy.Snapshot().Entries {
			if e.Kind == vault.KindAmount && e.CanonicalValue == "100" && e.TrustClass == vault.TrustTrusted {
				amt100 = e.Handle
			}
		}
		if amt100 == "" {
			t.Fatalf("missing typed 100 USDC handle: %+v", s1.privacy.Snapshot().Entries)
		}
		// Turn 2 has no current-turn typedAmounts; prior-turn Meta.TypedAssets=["USDC"] must still hold.
		s2 := &toolScope{
			api:        s1.api,
			privacy:    s1.privacy,
			out:        newResultBuilder(thread.ModeHostedStrict, s1.privacy, s1.seq+1),
			turnID:     "turn_calc_prior_2",
			seq:        s1.seq + 1,
			rpcProfile: s1.rpcProfile,
			wallet:     s1.wallet,
			hasWallet:  s1.hasWallet,
		}
		res, _ := execCalc(t, s2,
			map[string]any{"id": "c", "compare": map[string]string{"lhs": ethRef, "op": "gt", "rhs": ethRef}},
			map[string]any{"id": "pick", "choose": map[string]any{"cases": []map[string]string{{"when": "c", "then": amt100}}, "else": amt100, "asset": "ETH"}},
		)
		if res.Status != turn.StatusError || res.Code != "reference_asset_mismatch" {
			t.Fatalf("prior-turn 100 USDC bound to ETH = %+v, want reference_asset_mismatch", res)
		}
		resSub, _ := execCalc(t, s2,
			map[string]any{"id": "sub", "subtract": map[string]string{"from": ethRef, "minus": amt100}},
		)
		if resSub.Status != turn.StatusError || resSub.Code != "reference_asset_mismatch" {
			t.Fatalf("subtract(eth_bal, prior-turn 100 USDC) = %+v, want reference_asset_mismatch", resSub)
		}
		// Same asset (USDC) across turns succeeds and adopts USDC automatically.
		resOK, _ := execCalc(t, s2,
			map[string]any{"id": "half_ok", "divide": map[string]string{"of": amt100, "by": "2"}},
		)
		if resOK.Status != turn.StatusOK {
			t.Fatalf("prior-turn 100 USDC divide = %+v, want ok", resOK)
		}
	})

	t.Run("local_standard_plain_decimal_fiat_to_eth_rejected", func(t *testing.T) {
		s, _, ethRef := openScreenedCalc(t, thread.ModeLocalStandard, "Split $50 of ETH in half")
		res, _ := execCalc(t, s,
			map[string]any{"id": "c", "compare": map[string]string{"lhs": ethRef, "op": "gt", "rhs": ethRef}},
			map[string]any{"id": "pick", "choose": map[string]any{"cases": []map[string]string{{"when": "c", "then": "50"}}, "else": "50", "asset": "ETH"}},
		)
		if res.Status != turn.StatusError || res.Code != "currency_unit_mismatch" {
			t.Fatalf("local_standard choose(50 from $50, asset=ETH) = %+v, want currency_unit_mismatch", res)
		}
		res2, _ := execCalc(t, s,
			map[string]any{"id": "sub", "subtract": map[string]string{"from": ethRef, "minus": "50"}},
		)
		if res2.Status != turn.StatusError || res2.Code != "currency_unit_mismatch" {
			t.Fatalf("local_standard subtract(eth_bal, 50 from $50) = %+v, want currency_unit_mismatch", res2)
		}
	})
}

func errorsAs(err error, target *turn.RecoverableError) bool {
	if err == nil {
		return false
	}
	rec, ok := asRecoverable(err)
	if ok {
		*target = rec
	}
	return ok
}
