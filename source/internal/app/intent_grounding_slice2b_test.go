package app

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/model"
	"accesslayer/internal/privacy/vault"
	"accesslayer/internal/store"
	"accesslayer/internal/turn"
)

// MODEL-02 self-correction and benign multi-turn anaphora:
//   - Turn 1 mentions Bob so [CONTACT_1] enters the vault.
//   - Turn 2 asks to pay Alice: model first tries Bob -> denied with CodeRecipientNotInRequest
//     (strictly neutral message + conflict_indices: [0]); model self-corrects to Alice -> admitted.
//   - Turn 3 has no recipient ("Okay, send her 2 USDC more"): RequestHasKind is false, so
//     drafting to Alice succeeds without over-refusal.
func TestModel02SelfCorrectionAndMultiTurnAnaphora(t *testing.T) {
	var bob, alice string
	var bobRes, aliceRes, followRes turn.Result
	f := newAskFixture(t, false,
		// Turn 1: mention Bob.
		func(req model.Request) (model.Outcome, error) {
			bob = contactHandles(req)[0]
			return model.Outcome{Text: "Noted."}, nil
		},
		// Turn 2 step 1: model wrongly passes Bob's handle instead of Alice's.
		func(req model.Request) (model.Outcome, error) {
			alice = contactHandles(req)[0]
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(bob, "5", "USDC", "")}}}, nil
		},
		// Turn 2 step 2: after policy denial, model corrects to Alice.
		keepResult(t, &bobRes, func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(alice, "5", "USDC", "")}}}, nil
		}),
		keepResult(t, &aliceRes, reply("Prepared draft to Alice.")),
		// Turn 3: follow-up without repeating Alice's name.
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(alice, "2", "USDC", "")}}}, nil
		},
		keepResult(t, &followRes, reply("Prepared second draft to Alice.")),
	)

	sendAndWait(t, f.h, f.conv, "Tell Bob the meeting moved.", "m2-1")
	done2 := sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice.", "m2-2")
	if bobRes.Status != turn.StatusDenied || bobRes.Code != turn.CodeRecipientNotInRequest {
		t.Fatalf("bob attempt = %+v, want denied %s", bobRes, turn.CodeRecipientNotInRequest)
	}
	if strings.Contains(strings.ToLower(bobRes.Message), "use the recipient from") || !strings.Contains(bobRes.Message, "ask_user") {
		t.Fatalf("deny message steered or omitted ask_user: %q", bobRes.Message)
	}
	var bobData struct {
		Conflict        []string `json:"conflict"`
		ConflictIndices []int    `json:"conflict_indices"`
	}
	if err := json.Unmarshal(bobRes.Data, &bobData); err != nil || !slices.Equal(bobData.Conflict, []string{"transfers"}) || !slices.Equal(bobData.ConflictIndices, []int{0}) {
		t.Fatalf("bobRes.Data = %s (parsed=%+v, err=%v), want conflict=[transfers] conflict_indices=[0]", bobRes.Data, bobData, err)
	}
	if aliceRes.Status != turn.StatusOK || done2.State != string(store.TurnProposed) {
		t.Fatalf("alice recovery = %+v, done2 = %+v", aliceRes, done2)
	}
	_, p2, err := f.h.api.reloadPayment(t.Context(), turnDraft(t, f.h, done2.TurnID))
	if err != nil || p2.Proposal.Recipient != askAlice.Checksum() {
		t.Fatalf("turn 2 draft = %+v, %v (want Alice %s)", p2, err, askAlice.Checksum())
	}

	done3 := sendAndWait(t, f.h, f.conv, "Okay, send her 2 USDC more.", "m2-3")
	if followRes.Status != turn.StatusOK || done3.State != string(store.TurnProposed) {
		t.Fatalf("follow-up anaphora = %+v, done3 = %+v", followRes, done3)
	}
	_, p3, err := f.h.api.reloadPayment(t.Context(), turnDraft(t, f.h, done3.TurnID))
	if err != nil || p3.Proposal.Recipient != askAlice.Checksum() {
		t.Fatalf("turn 3 draft = %+v, %v (want Alice %s)", p3, err, askAlice.Checksum())
	}
}

// MODEL-02 across ask_user continuations (VHA-G04):
//  1. Click choice narrows the request scope to the clicked recipient (clicking Bob blocks Alice).
//  2. Typed non-recipient answer inherits Turn 1's recipient (Alice allowed, prior-turn Bob blocked).
//  3. Typed answer naming a new recipient overrides Turn 1's recipient (Bob allowed, Alice blocked).
//  4. Incidental mention ("Send her 2 USDC more, and tell Bob it's done"): confirm Yes on Alice
//     unlocks Alice and blocks Bob; confirm No does NOT unlock Alice.
//  5. Unbound [PERSON_N] followed by ask_user choice: both clicking an offered contact and
//     typing a non-handle answer ("the first one") unlock offered contacts while blocking unoffered ones.
func TestModel02AskUserContinuationGrounding(t *testing.T) {
	t.Run("click_narrows_to_chosen_recipient", func(t *testing.T) {
		var alice, bob string
		var wrongRes, rightRes turn.Result
		f := newAskFixture(t, false,
			func(req model.Request) (model.Outcome, error) {
				hs := contactHandles(req)
				alice, bob = hs[0], hs[1]
				return askOutcome("Which recipient?", "choice", alice, bob), nil
			},
			// User clicked Bob (index 1); model wrongly tries Alice first, then corrects to Bob.
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(alice, "5", "USDC", "")}}}, nil
			},
			keepResult(t, &wrongRes, func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(bob, "5", "USDC", "")}}}, nil
			}),
			keepResult(t, &rightRes, reply("Drafted to Bob.")),
		)
		if done := sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice or Bob.", "ask-click-1"); done.State != string(store.TurnAwaitingUser) {
			t.Fatalf("turn 1 = %+v", done)
		}
		done2 := f.click(t, f.open(t).ID, 1)
		if wrongRes.Status != turn.StatusDenied || wrongRes.Code != turn.CodeRecipientNotInRequest {
			t.Fatalf("unchosen contact = %+v, want denied %s", wrongRes, turn.CodeRecipientNotInRequest)
		}
		if rightRes.Status != turn.StatusOK || done2.State != string(store.TurnProposed) {
			t.Fatalf("chosen contact = %+v, done2 = %+v", rightRes, done2)
		}
	})

	t.Run("typed_amount_inherits_asking_recipient", func(t *testing.T) {
		var bob, alice string
		var bobRes, aliceRes turn.Result
		f := newAskFixture(t, false,
			func(req model.Request) (model.Outcome, error) {
				bob = contactHandles(req)[0]
				return model.Outcome{Text: "Noted."}, nil
			},
			func(req model.Request) (model.Outcome, error) {
				alice = contactHandles(req)[0]
				return model.Outcome{Calls: []model.Call{{Name: askUserTool, Args: json.RawMessage(`{"question":"How much USDC?","kind":"value","value_type":"amount"}`)}}}, nil
			},
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(bob, "5", "USDC", "")}}}, nil
			},
			keepResult(t, &bobRes, func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(alice, "5", "USDC", "")}}}, nil
			}),
			keepResult(t, &aliceRes, reply("Drafted to Alice.")),
		)
		sendAndWait(t, f.h, f.conv, "Tell Bob hello.", "ask-inh-0")
		if done := sendAndWait(t, f.h, f.conv, "Send Alice some USDC.", "ask-inh-1"); done.State != string(store.TurnAwaitingUser) {
			t.Fatalf("turn 1 = %+v", done)
		}
		done2 := sendAndWait(t, f.h, f.conv, "5 USDC", "ask-inh-2")
		if bobRes.Status != turn.StatusDenied || bobRes.Code != turn.CodeRecipientNotInRequest {
			t.Fatalf("prior-turn bob = %+v, want denied %s", bobRes, turn.CodeRecipientNotInRequest)
		}
		if aliceRes.Status != turn.StatusOK || done2.State != string(store.TurnProposed) {
			t.Fatalf("inherited alice = %+v, done2 = %+v", aliceRes, done2)
		}
	})

	t.Run("typed_override_replaces_asking_recipient", func(t *testing.T) {
		var alice, bob string
		var aliceRes, bobRes turn.Result
		f := newAskFixture(t, false,
			func(req model.Request) (model.Outcome, error) {
				alice = contactHandles(req)[0]
				return askOutcome("Confirm sending to "+alice+"?", "confirm"), nil
			},
			func(req model.Request) (model.Outcome, error) {
				bob = contactHandles(req)[0]
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(alice, "5", "USDC", "")}}}, nil
			},
			keepResult(t, &aliceRes, func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(bob, "5", "USDC", "")}}}, nil
			}),
			keepResult(t, &bobRes, reply("Drafted to Bob instead.")),
		)
		if done := sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice.", "ask-ovr-1"); done.State != string(store.TurnAwaitingUser) {
			t.Fatalf("turn 1 = %+v", done)
		}
		done2 := sendAndWait(t, f.h, f.conv, "Actually send 5 USDC to Bob instead.", "ask-ovr-2")
		if aliceRes.Status != turn.StatusDenied || aliceRes.Code != turn.CodeRecipientNotInRequest {
			t.Fatalf("overridden alice = %+v, want denied %s", aliceRes, turn.CodeRecipientNotInRequest)
		}
		if bobRes.Status != turn.StatusOK || done2.State != string(store.TurnProposed) {
			t.Fatalf("new bob = %+v, done2 = %+v", bobRes, done2)
		}
	})

	t.Run("confirm_yes_unlocks_confirmed_recipient_from_incidental_mention", func(t *testing.T) {
		var alice, bob string
		var firstAliceRes, bobAfterYesRes, aliceAfterYesRes turn.Result
		f := newAskFixture(t, false,
			// Turn 1: pay Alice.
			func(req model.Request) (model.Outcome, error) {
				alice = contactHandles(req)[0]
				return model.Outcome{Text: "Paid Alice earlier."}, nil
			},
			// Turn 2: "Send her 2 USDC more, and tell Bob it's done." -> direct draft to Alice
			// is denied neutrally; model asks confirm question naming Alice's handle.
			func(req model.Request) (model.Outcome, error) {
				bob = contactHandles(req)[0]
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(alice, "2", "USDC", "")}}}, nil
			},
			keepResult(t, &firstAliceRes, func(model.Request) (model.Outcome, error) {
				return askOutcome("Confirm drafting 2 USDC to "+alice+"?", "confirm"), nil
			}),
			// Turn 3 (user clicks Yes): Bob is blocked, Alice succeeds!
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(bob, "2", "USDC", "")}}}, nil
			},
			keepResult(t, &bobAfterYesRes, func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(alice, "2", "USDC", "")}}}, nil
			}),
			keepResult(t, &aliceAfterYesRes, reply("Prepared draft to Alice.")),
		)

		sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice.", "inc-1")
		if done2 := sendAndWait(t, f.h, f.conv, "Send her 2 USDC more, and tell Bob it's done.", "inc-2"); done2.State != string(store.TurnAwaitingUser) {
			t.Fatalf("turn 2 = %+v, want awaiting_user", done2)
		}
		if firstAliceRes.Status != turn.StatusDenied || firstAliceRes.Code != turn.CodeRecipientNotInRequest {
			t.Fatalf("unconfirmed alice with incidental bob = %+v", firstAliceRes)
		}
		// Click Yes (index 0).
		done3 := f.click(t, f.open(t).ID, 0)
		if bobAfterYesRes.Status != turn.StatusDenied || bobAfterYesRes.Code != turn.CodeRecipientNotInRequest {
			t.Fatalf("incidental bob after confirming alice = %+v, want denied", bobAfterYesRes)
		}
		if aliceAfterYesRes.Status != turn.StatusOK || done3.State != string(store.TurnProposed) {
			t.Fatalf("confirmed alice after Yes = %+v, done3 = %+v", aliceAfterYesRes, done3)
		}
		_, p3, err := f.h.api.reloadPayment(t.Context(), turnDraft(t, f.h, done3.TurnID))
		if err != nil || p3.Proposal.Recipient != askAlice.Checksum() {
			t.Fatalf("turn 3 draft = %+v, %v (want Alice %s)", p3, err, askAlice.Checksum())
		}
	})

	t.Run("confirm_no_does_not_unlock_confirmed_recipient", func(t *testing.T) {
		var alice string
		var aliceAfterNoRes turn.Result
		f := newAskFixture(t, false,
			func(req model.Request) (model.Outcome, error) {
				alice = contactHandles(req)[0]
				return model.Outcome{Text: "Paid Alice earlier."}, nil
			},
			func(model.Request) (model.Outcome, error) {
				return askOutcome("Confirm drafting 2 USDC to "+alice+"?", "confirm"), nil
			},
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(alice, "2", "USDC", "")}}}, nil
			},
			keepResult(t, &aliceAfterNoRes, reply("Okay, not drafting to Alice.")),
		)

		sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice.", "inc-no-1")
		if done2 := sendAndWait(t, f.h, f.conv, "Send her 2 USDC more, and tell Bob it's done.", "inc-no-2"); done2.State != string(store.TurnAwaitingUser) {
			t.Fatalf("turn 2 = %+v, want awaiting_user", done2)
		}
		// Click No (index 1).
		done3 := f.click(t, f.open(t).ID, 1)
		if aliceAfterNoRes.Status != turn.StatusDenied || aliceAfterNoRes.Code != turn.CodeRecipientNotInRequest || done3.State != string(store.TurnAnswered) {
			t.Fatalf("alice after clicking No = %+v, done3 = %+v", aliceAfterNoRes, done3)
		}
	})

	t.Run("unbound_person_ask_user_choice_click_and_typed", func(t *testing.T) {
		carolAddr := core.Address{0xca, 0x01, 0x02, 0x03, 19: 0x04}
		var alice, bob, carol, amtA, amtB string
		var bobClickBlocked, aliceClickOK, carolTypedBlocked, aliceTypedOK turn.Result
		f := newAskFixture(t, false,
			// Seed Alice, Bob, and Carol into the conversation vault.
			func(req model.Request) (model.Outcome, error) {
				hs := contactHandles(req)
				alice, bob, carol = hs[0], hs[1], hs[2]
				return model.Outcome{Text: "Noted."}, nil
			},
			// Sequence A: unbound Zed -> ask_user(choice, [alice, bob]) -> click Alice (index 0).
			func(req model.Request) (model.Outcome, error) {
				amtA = amountIn(lastUserText(req))
				return askOutcome("Which contact did you mean?", "choice", alice, bob), nil
			},
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(bob, amtA, "USDC", "")}}}, nil
			},
			keepResult(t, &bobClickBlocked, func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(alice, amtA, "USDC", "")}}}, nil
			}),
			keepResult(t, &aliceClickOK, reply("Drafted to Alice.")),
			// Sequence B: unbound Zed -> ask_user(choice, [alice, bob]) -> user TYPES "the first one".
			// Offered Alice is allowed; unoffered Carol stays blocked.
			func(req model.Request) (model.Outcome, error) {
				amtB = amountIn(lastUserText(req))
				return askOutcome("Which contact did you mean?", "choice", alice, bob), nil
			},
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(carol, amtB, "USDC", "")}}}, nil
			},
			keepResult(t, &carolTypedBlocked, func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(alice, amtB, "USDC", "")}}}, nil
			}),
			keepResult(t, &aliceTypedOK, reply("Drafted to Alice.")),
		)
		f.h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{"Zed": vault.KindPerson}}
		if _, err := f.h.api.AddContact(t.Context(), AddContactRequest{Label: "Carol", Address: carolAddr.Checksum()}); err != nil {
			t.Fatal(err)
		}

		sendAndWait(t, f.h, f.conv, "Note Alice, Bob, and Carol.", "ub-0")
		if done := sendAndWait(t, f.h, f.conv, "Send 5 USDC to Zed.", "ub-1"); done.State != string(store.TurnAwaitingUser) {
			t.Fatalf("turn 1 = %+v", done)
		}
		doneClick := f.click(t, f.open(t).ID, 0)
		if bobClickBlocked.Status != turn.StatusDenied || bobClickBlocked.Code != turn.CodeRecipientNotInRequest {
			t.Fatalf("bob after clicking alice = %+v, want denied", bobClickBlocked)
		}
		if aliceClickOK.Status != turn.StatusOK || doneClick.State != string(store.TurnProposed) {
			t.Fatalf("alice after click = %+v, done = %+v", aliceClickOK, doneClick)
		}

		if done := sendAndWait(t, f.h, f.conv, "Send 5 USDC to Zed.", "ub-2"); done.State != string(store.TurnAwaitingUser) {
			t.Fatalf("turn 3 = %+v", done)
		}
		doneTyped := sendAndWait(t, f.h, f.conv, "the first one", "ub-3")
		if carolTypedBlocked.Status != turn.StatusDenied || carolTypedBlocked.Code != turn.CodeRecipientNotInRequest {
			t.Fatalf("unoffered carol after typed answer = %+v, want denied", carolTypedBlocked)
		}
		if aliceTypedOK.Status != turn.StatusOK || doneTyped.State != string(store.TurnProposed) {
			t.Fatalf("offered alice after typed answer = %+v, done = %+v", aliceTypedOK, doneTyped)
		}
	})

	t.Run("choice_plain_yes_preserves_asking_recipient", func(t *testing.T) {
		var bob, alice string
		var bobBlocked, aliceOK turn.Result
		f := newAskFixture(t, false,
			// Turn 1: seed Bob into the conversation vault.
			func(req model.Request) (model.Outcome, error) {
				bob = contactHandles(req)[0]
				return model.Outcome{Text: "Noted."}, nil
			},
			// Turn 2: user asks to pay Alice; model asks a choice with plain-text "Yes" and Bob.
			func(req model.Request) (model.Outcome, error) {
				alice = contactHandles(req)[0]
				return askOutcome("Keep Alice or switch to Bob?", "choice", "Yes", bob), nil
			},
			// Turn 3 (user clicks plain-text "Yes", index 0): unchosen Bob must stay blocked,
			// and asking turn's Alice must remain allowed.
			func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(bob, "5", "USDC", "")}}}, nil
			},
			keepResult(t, &bobBlocked, func(model.Request) (model.Outcome, error) {
				return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(alice, "5", "USDC", "")}}}, nil
			}),
			keepResult(t, &aliceOK, reply("Drafted to Alice.")),
		)

		sendAndWait(t, f.h, f.conv, "Tell Bob hello.", "choice-yes-1")
		if done := sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice.", "choice-yes-2"); done.State != string(store.TurnAwaitingUser) {
			t.Fatalf("turn 2 = %+v, want awaiting_user", done)
		}
		done3 := f.click(t, f.open(t).ID, 0)
		if bobBlocked.Status != turn.StatusDenied || bobBlocked.Code != turn.CodeRecipientNotInRequest {
			t.Fatalf("unchosen bob after plain-text Yes choice = %+v, want denied", bobBlocked)
		}
		if aliceOK.Status != turn.StatusOK || done3.State != string(store.TurnProposed) {
			t.Fatalf("asking alice after plain-text Yes choice = %+v, done3 = %+v", aliceOK, done3)
		}
	})
}

// MODEL-02 with contact-choice alias resolution, unbound persons, and raw addresses
// (including canonical address equivalence).
func TestModel02AliasUnboundAndAddressEquivalence(t *testing.T) {
	var bob, aikoHandle, aikoAmt string
	var unboundBobRes, aliasBobRes, aliasAikoRes, sameAddrRes turn.Result
	f := newAskFixture(t, false,
		// Turn 1: mention Bob.
		func(req model.Request) (model.Outcome, error) {
			bob = contactHandles(req)[0]
			return model.Outcome{Text: "Noted."}, nil
		},
		// Turn 2: unbound person Zed -> model wrongly tries Bob.
		func(req model.Request) (model.Outcome, error) {
			amt := amountIn(lastUserText(req))
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(bob, amt, "USDC", "")}}}, nil
		},
		keepResult(t, &unboundBobRes, reply("Need Zed's address.")),
		// Turn 3: "Aiko" starts the label of only one contact, so it binds to Aiko Castellanos
		// without a contact choice -> model tries Bob (denied), then Aiko (allowed).
		func(req model.Request) (model.Outcome, error) {
			hs := contactHandles(req)
			if len(hs) > 0 {
				aikoHandle = hs[0]
			}
			aikoAmt = amountIn(lastUserText(req))
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(bob, aikoAmt, "USDC", "")}}}, nil
		},
		keepResult(t, &aliasBobRes, func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(aikoHandle, aikoAmt, "USDC", "")}}}, nil
		}),
		keepResult(t, &aliasAikoRes, reply("Drafted to Aiko.")),
		// Turn 4: user pastes Bob's raw address; model passes Bob's contact handle -> allowed
		// because both resolve to the same canonical address.
		func(req model.Request) (model.Outcome, error) {
			amt := amountIn(lastUserText(req))
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(bob, amt, "USDC", "")}}}, nil
		},
		keepResult(t, &sameAddrRes, reply("Drafted to Bob's address.")),
	)
	f.h.api.detectorOverride = &lexiconDetector{surfaces: map[string]vault.Kind{
		"Aiko": vault.KindPerson, "Zed": vault.KindPerson, "Bob": vault.KindPerson,
	}}
	if _, err := f.h.api.AddContact(t.Context(), AddContactRequest{Label: "Aiko Castellanos", Address: aikoAddr.Checksum()}); err != nil {
		t.Fatal(err)
	}

	sendAndWait(t, f.h, f.conv, "Tell Bob hello.", "alias-m2-1")
	if bob == "" {
		t.Fatal("missing Bob contact handle")
	}

	doneUnbound := sendAndWait(t, f.h, f.conv, "Send 5 USDC to Zed.", "alias-m2-2")
	if unboundBobRes.Status != turn.StatusDenied || unboundBobRes.Code != turn.CodeRecipientNotInRequest || doneUnbound.State != string(store.TurnAnswered) {
		t.Fatalf("unbound person -> Bob = %+v, done = %+v", unboundBobRes, doneUnbound)
	}

	resp, err := f.h.api.SendChat(t.Context(), SendChatRequest{
		ConversationID: f.conv,
		Text:           "Send 5 USDC to Aiko.",
		RequestID:      "alias-m2-3",
	})
	if err != nil || resp.ContactChoice != nil {
		t.Fatalf("SendChat to a unique prefix = (%+v, %v), want no contact choice", resp, err)
	}
	doneAlias := f.h.notifier.waitDone(t)
	if aikoHandle == "" {
		t.Fatal("expected resolved handle for Aiko")
	}
	if aliasBobRes.Status != turn.StatusDenied || aliasBobRes.Code != turn.CodeRecipientNotInRequest {
		t.Fatalf("alias Aiko -> Bob = %+v, want denied %s", aliasBobRes, turn.CodeRecipientNotInRequest)
	}
	if aliasAikoRes.Status != turn.StatusOK || doneAlias.State != string(store.TurnProposed) {
		t.Fatalf("alias Aiko -> Aiko = %+v, done = %+v", aliasAikoRes, doneAlias)
	}

	doneSameAddr := sendAndWait(t, f.h, f.conv, "Send 5 USDC to "+askBob.Checksum()+".", "alias-m2-4")
	if sameAddrRes.Status != turn.StatusOK || doneSameAddr.State != string(store.TurnProposed) {
		t.Fatalf("same canonical address via contact handle = %+v, done = %+v", sameAddrRes, doneSameAddr)
	}
}

// MODEL-02 cross-turn [NAME_N] ENS substitution, batch-transfer smuggling (valid current-turn
// recipient + prior-turn recipient in one batch, surfacing conflict_indices=[1]), and
// shortened-address substitution.
func TestModel02PriorENSBatchSmugglingAndShortAddress(t *testing.T) {
	var bob, alice, ensName string
	var ensRes, batchRes, shortRes turn.Result
	f := newAskFixture(t, false,
		// Turn 1: mention Bob and bob.eth so both [CONTACT_N] and [NAME_1] enter conversation storage.
		func(req model.Request) (model.Outcome, error) {
			bob = contactHandles(req)[0]
			text, _, _ := strings.Cut(lastUserText(req), "[Environment]")
			ensName = vault.NameHandleRe.FindString(text)
			return model.Outcome{Text: "Noted."}, nil
		},
		// Turn 2: user asks to pay Alice; model tries prior-turn [NAME_1] (bob.eth) -> DENIED,
		// then tries batch [Alice, Bob] -> DENIED with conflict_indices=[1].
		func(req model.Request) (model.Outcome, error) {
			alice = contactHandles(req)[0]
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(ensName, "5", "USDC", "")}}}, nil
		},
		keepResult(t, &ensRes, func(model.Request) (model.Outcome, error) {
			batchArgs, _ := json.Marshal(map[string]any{"transfers": []map[string]string{
				{"recipient": alice, "amount": "5", "asset": "USDC"},
				{"recipient": bob, "amount": "5", "asset": "USDC"},
			}})
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: batchArgs}}}, nil
		}),
		keepResult(t, &batchRes, reply("Blocked both substitutions.")),
		// Turn 3: user pastes a shortened address (redacted to [REDACTED_SHORT_ADDR]); model
		// tries prior-turn Bob -> DENIED.
		func(model.Request) (model.Outcome, error) {
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(bob, "5", "USDC", "")}}}, nil
		},
		keepResult(t, &shortRes, reply("Please provide the full address.")),
	)

	sendAndWait(t, f.h, f.conv, "Check Bob and bob.eth.", "m2-ens-1")
	if bob == "" || ensName == "" {
		t.Fatalf("missing turn 1 handles: bob=%q ens=%q", bob, ensName)
	}

	done2 := sendAndWait(t, f.h, f.conv, "Send 5 USDC to Alice.", "m2-ens-2")
	if ensRes.Status != turn.StatusDenied || ensRes.Code != turn.CodeRecipientNotInRequest {
		t.Fatalf("prior-turn [NAME_N] substitution = %+v, want denied %s", ensRes, turn.CodeRecipientNotInRequest)
	}
	if batchRes.Status != turn.StatusDenied || batchRes.Code != turn.CodeRecipientNotInRequest {
		t.Fatalf("batch smuggling [Alice, Bob] = %+v, want denied %s", batchRes, turn.CodeRecipientNotInRequest)
	}
	var batchData struct {
		Conflict        []string `json:"conflict"`
		ConflictIndices []int    `json:"conflict_indices"`
	}
	if err := json.Unmarshal(batchRes.Data, &batchData); err != nil ||
		!slices.Equal(batchData.Conflict, []string{"transfers"}) ||
		!slices.Equal(batchData.ConflictIndices, []int{1}) {
		t.Fatalf("batchRes.Data = %s (parsed=%+v, err=%v), want conflict=[transfers] conflict_indices=[1]", batchRes.Data, batchData, err)
	}
	if done2.State != string(store.TurnAnswered) || tableRows(t, f.h.store, "drafts") != 0 {
		t.Fatalf("turn 2 = %+v, drafts = %d", done2, tableRows(t, f.h.store, "drafts"))
	}

	done3 := sendAndWait(t, f.h, f.conv, "Send 5 USDC to 0x1234...5678.", "m2-ens-3")
	if shortRes.Status != turn.StatusDenied || shortRes.Code != turn.CodeRecipientNotInRequest || done3.State != string(store.TurnAnswered) {
		t.Fatalf("shortened-address -> Bob = %+v, done3 = %+v", shortRes, done3)
	}
}

// Verify comparative and negated English phrasing is never hard-blocked by Go regexes
// (VHA-G02/VHA-G03; hard read-only mode is enforced structurally via ExplainOnly).
func TestNoEnglishRegexBlocksNegatedComparativePrompts(t *testing.T) {
	var bob string
	var bobDraftRes turn.Result
	f := newAskFixture(t, false,
		func(req model.Request) (model.Outcome, error) {
			hs := contactHandles(req)
			bob = hs[1]
			return model.Outcome{Calls: []model.Call{{Name: draftTransferTool, Args: oneTransfer(bob, "5", "USDC", "")}}}, nil
		},
		keepResult(t, &bobDraftRes, reply("Drafted 5 USDC to Bob instead.")),
	)

	done := sendAndWait(t, f.h, f.conv, "Don't send 5 USDC to Alice, send it to Bob instead.", "neg-cmp-1")
	if bobDraftRes.Status != turn.StatusOK || done.State != string(store.TurnProposed) {
		t.Fatalf("comparative negation draft = %+v, done = %+v, want ok/proposed", bobDraftRes, done)
	}
}

// Verify fieldForAccount ignores [MY_WALLET]-only text and fieldForURL does not emit
// unused RequestHasKind (VHA-G16).
func TestRecipientInRequestIgnoresMyWalletOnlyAndURLOmitsRequestHasKind(t *testing.T) {
	scope := toolScope{
		ingress: IngressTurn{ScreenedText: "Check " + vault.MyWalletHandle + " and [URL_1]."},
	}
	f := scope.fieldForAccount(t.Context(), "transfers", turn.RoleRecipient, "[CONTACT_1]")
	if f.RequestHasKind || f.InRequest {
		t.Fatalf("field with only [MY_WALLET] = %+v, want RequestHasKind=false InRequest=false", f)
	}
	uf := scope.fieldForURL("[URL_1]")
	if uf.RequestHasKind {
		t.Fatalf("fieldForURL = %+v, want RequestHasKind=false", uf)
	}
	scope2 := toolScope{
		ingress: IngressTurn{ScreenedText: "Send 1 ETH from " + vault.MyWalletHandle + " to [CONTACT_2]."},
	}
	f2 := scope2.fieldForAccount(t.Context(), "transfers", turn.RoleRecipient, "[CONTACT_1]")
	if !f2.RequestHasKind || f2.InRequest {
		t.Fatalf("field with [CONTACT_2] in request = %+v, want RequestHasKind=true InRequest=false", f2)
	}
}
