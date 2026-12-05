package turn

import (
	"slices"
	"strings"
	"testing"
)

func TestDecide(t *testing.T) {
	read := Spec{Reads: ReadsPrivate, Egress: EgressResolved}
	draft := Spec{Reads: ReadsPrivate, Egress: EgressResolved, Effect: EffectDraft}
	perm := Spec{Reads: ReadsPrivate, Egress: EgressResolved, Effect: EffectPermission}
	search := Spec{Ingests: true, Egress: EgressFreeText, Spends: SpendX402Budget}
	fetch := Spec{Ingests: true, Egress: EgressURL, Spends: SpendX402Budget}
	write := Spec{Effect: EffectLocalWrite}
	ask := Spec{Interactive: true}
	service := Spec{Reads: ReadsPrivate, Egress: EgressService}
	for _, tc := range []struct {
		name   string
		spec   Spec
		fields []Field
		flags  Flags
		code   string
	}{
		{"read in a fresh turn", read, nil, Flags{}, ""},
		{"read after page text", read, nil, Flags{PageText: true, WebCall: true}, ""},
		{"read after a draft", read, nil, Flags{Drafted: true, PrivateRead: true}, ""},
		{"draft in a fresh turn", draft, nil, Flags{}, ""},
		{"draft after a read", draft, nil, Flags{PrivateRead: true}, ""},
		{"draft after a web call with no page text", draft, nil, Flags{WebCall: true}, ""},
		{"draft after page text", draft, nil, Flags{PageText: true, WebCall: true}, CodePageTextInTurn},
		{"draft recipient grounded in current request", draft, []Field{{Name: "transfers", Role: RoleRecipient, Origin: OriginSaved, Authority: AuthUser, InRequest: true, RequestHasKind: true}}, Flags{}, ""},
		{"draft recipient from prior turn when request has no recipient", draft, []Field{{Name: "transfers", Role: RoleRecipient, Origin: OriginSaved, Authority: AuthUser, InRequest: false, RequestHasKind: false}}, Flags{}, ""},
		{"draft trusted recipient conflicts with current request recipient", draft, []Field{{Name: "transfers", Role: RoleRecipient, Origin: OriginSaved, Authority: AuthUser, InRequest: false, RequestHasKind: true}}, Flags{}, CodeRecipientNotInRequest},
		{"draft untrusted recipient deferred to tool resolver even when request has recipient", draft, []Field{{Name: "transfers", Role: RoleRecipient, Origin: OriginPage, Authority: AuthUntrusted, InRequest: false, RequestHasKind: true}}, Flags{}, ""},
		{"permission trusted recipient conflicts with current request recipient", perm, []Field{{Name: "recipient", Role: RoleRecipient, Origin: OriginSaved, Authority: AuthUser, InRequest: false, RequestHasKind: true}}, Flags{}, CodeRecipientNotInRequest},
		{"local write recipient from prior turn is not blocked by draft conflict rule", write, []Field{{Name: "address", Role: RoleRecipient, Origin: OriginSaved, Authority: AuthUser, InRequest: false, RequestHasKind: true}}, Flags{}, ""},
		{"draft after a draft (multi-draft allowed across steps)", draft, nil, Flags{Drafted: true, PrivateRead: true}, ""},
		{"draft after drafts were turned off", draft, nil, Flags{DraftsOff: true, PrivateRead: true}, CodeDraftsOffInTurn},
		{"permission after page text", perm, nil, Flags{PageText: true, WebCall: true}, CodePageTextInTurn},
		{"permission with trusted fields", perm, []Field{{Name: "spender", Role: RoleSpender, Origin: OriginUser, Authority: AuthUser}, {Name: "amount", Role: RoleAmount, Origin: OriginUser, Authority: AuthUser}}, Flags{}, ""},
		{"permission with nil fields fails closed", perm, nil, Flags{}, CodeUntrustedPermission},
		{"permission with empty origin fails closed", perm, []Field{{Name: "spender", Role: RoleSpender}}, Flags{}, CodeUntrustedPermission},
		{"permission with derived origin fails closed", perm, []Field{{Name: "amount", Role: RoleAmount, Origin: OriginDerived}}, Flags{}, CodeUntrustedPermission},
		{"permission with other origin fails closed", perm, []Field{{Name: "spender", Role: RoleSpender, Origin: Origin("other")}}, Flags{}, CodeUntrustedPermission},
		{"permission with untrusted spender", perm, []Field{{Name: "spender", Role: RoleSpender, Origin: OriginPage, Authority: AuthUntrusted}}, Flags{}, CodeUntrustedPermission},
		{"permission with untrusted origin without authority", perm, []Field{{Name: "amount", Role: RoleAmount, Origin: OriginDocument}}, Flags{}, CodeUntrustedPermission},
		{"search in a fresh turn", search, nil, Flags{}, ""},
		{"search after page text", search, nil, Flags{PageText: true, WebCall: true}, CodeSearchNotFirst},
		{"search after a web call", search, nil, Flags{WebCall: true}, CodeSearchNotFirst},
		{"search after a private read", search, nil, Flags{PrivateRead: true}, CodeSearchNotFirst},
		{"search under cross-turn trifecta", search, nil, Flags{ConvPrivate: true, ConvUntrusted: true}, CodeTrifectaEgress},
		{"search under trifecta beats search_not_first", search, nil, Flags{PrivateRead: true, ConvPrivate: true, ConvUntrusted: true}, CodeTrifectaEgress},
		{"search with only prior private read", search, nil, Flags{ConvPrivate: true}, ""},
		{"search with only prior untrusted", search, nil, Flags{ConvUntrusted: true}, ""},
		{"fetch in a fresh turn", fetch, nil, Flags{}, ""},
		{"fetch after page text", fetch, nil, Flags{PageText: true, WebCall: true}, ""},
		{"fetch after a read", fetch, nil, Flags{PrivateRead: true}, ""},
		{"fetch untrusted url under cross-turn trifecta", fetch, []Field{{Name: "url", Role: RoleURL, Origin: OriginPage, Authority: AuthUntrusted}}, Flags{ConvPrivate: true, ConvUntrusted: true}, CodeTrifectaEgress},
		{"fetch missing url field under cross-turn trifecta fails closed", fetch, nil, Flags{ConvPrivate: true, ConvUntrusted: true}, CodeTrifectaEgress},
		{"fetch user url under cross-turn trifecta allowed", fetch, []Field{{Name: "url", Role: RoleURL, Origin: OriginUser, Authority: AuthUser}}, Flags{ConvPrivate: true, ConvUntrusted: true}, ""},
		{"fetch after a draft", fetch, nil, Flags{Drafted: true, PrivateRead: true}, CodeDraftInTurn},
		{"search after a draft", search, nil, Flags{Drafted: true}, CodeDraftInTurn},
		{"local write in a fresh turn", write, nil, Flags{}, ""},
		{"local write after a web call with no page text", write, nil, Flags{WebCall: true}, ""},
		{"local write after page text", write, nil, Flags{PageText: true, WebCall: true}, CodePageTextInTurn},
		{"local write after prior untrusted turn", write, nil, Flags{ConvUntrusted: true}, CodeUntrustedWrite},
		{"local write after a draft", write, nil, Flags{Drafted: true}, ""},
		{"service read in a fresh turn", service, nil, Flags{}, ""},
		{"service read after page text", service, nil, Flags{PageText: true, WebCall: true}, ""},
		{"service read after a draft", service, nil, Flags{Drafted: true, PrivateRead: true}, ""},
		{"service read without public target under cross-turn trifecta", service, nil, Flags{ConvPrivate: true, ConvUntrusted: true}, CodeTrifectaEgress},
		{"service read on pinned public contract under cross-turn trifecta allowed", service, []Field{{Name: "contract", Role: RoleTarget, Origin: OriginPublicContract, Authority: AuthProtocol}}, Flags{ConvPrivate: true, ConvUntrusted: true}, ""},
		{"service read on pinned contract with model arg under cross-turn trifecta denied", service, []Field{{Name: "contract", Role: RoleTarget, Origin: OriginPublicContract, Authority: AuthProtocol}, {Name: "args[0]", Role: RoleAmount, Origin: OriginModel, Authority: AuthUntrusted}}, Flags{ConvPrivate: true, ConvUntrusted: true}, CodeTrifectaEgress},
		{"service read on unpinned address under cross-turn trifecta denied", service, []Field{{Name: "contract", Role: RoleTarget, Origin: OriginPage, Authority: AuthUntrusted}}, Flags{ConvPrivate: true, ConvUntrusted: true}, CodeTrifectaEgress},
		{"service read with only prior private read", service, nil, Flags{ConvPrivate: true}, ""},
		{"service read with only prior untrusted", service, nil, Flags{ConvUntrusted: true}, ""},
		{"question in a fresh turn", ask, nil, Flags{}, ""},
		{"question after a read", ask, nil, Flags{PrivateRead: true}, ""},
		{"question after a web call with no page text", ask, nil, Flags{WebCall: true}, ""},
		{"question after a draft", ask, nil, Flags{Drafted: true, PrivateRead: true}, CodeQuestionDraft},
		{"question after page text", ask, nil, Flags{PageText: true, WebCall: true}, CodeQuestionPage},
	} {
		for _, kind := range []TurnKind{TurnUser, TurnAnswer} {
			t.Run(tc.name, func(t *testing.T) {
				d := Decide(tc.spec, tc.fields, tc.flags, kind, false)
				want := Allow
				if tc.code != "" {
					want = Deny
				}
				if d.Answer != want || d.Code != tc.code {
					t.Fatalf("Decide(kind %d) = %+v, want answer %d code %q", kind, d, want, tc.code)
				}
				if d.Code != "" && denyMessages[d.Code] == "" {
					t.Fatalf("code %s has no message", d.Code)
				}
			})
		}
	}
	if d := Decide(ask, nil, Flags{}, TurnUser, true); d.Answer != Allow {
		t.Fatalf("question under explainOnly = %+v; a question has no effect", d)
	}
	batchConflict := Decide(draft, []Field{
		{Name: "transfers", Role: RoleRecipient, Origin: OriginSaved, Authority: AuthUser, InRequest: true, RequestHasKind: true, HasIndex: true, Index: 0},
		{Name: "transfers", Role: RoleRecipient, Origin: OriginSaved, Authority: AuthUser, InRequest: false, RequestHasKind: true, HasIndex: true, Index: 1},
		{Name: "transfers", Role: RoleRecipient, Origin: OriginSaved, Authority: AuthUser, InRequest: false, RequestHasKind: true, HasIndex: true, Index: 3},
	}, Flags{}, TurnUser, false)
	if batchConflict.Answer != Deny || batchConflict.Code != CodeRecipientNotInRequest ||
		!slices.Equal(batchConflict.Conflict, []string{"transfers"}) ||
		!slices.Equal(batchConflict.ConflictIndices, []int{1, 3}) {
		t.Fatalf("batch recipient conflict = %+v, want Conflict=[transfers] ConflictIndices=[1 3]", batchConflict)
	}
	// Deny text for CodeRecipientNotInRequest must remain strictly neutral (never steer
	// toward an incidental contact in the current message; VHA-G04).
	msg := denyMessages[CodeRecipientNotInRequest]
	if strings.Contains(strings.ToLower(msg), "use the recipient from") || !strings.Contains(msg, "ask_user") {
		t.Fatalf("CodeRecipientNotInRequest message must be neutral and direct to ask_user, got %q", msg)
	}
}

func TestDecideExplainOnly(t *testing.T) {
	read := Spec{Reads: ReadsPrivate, Egress: EgressResolved}
	draft := Spec{Reads: ReadsPrivate, Egress: EgressResolved, Effect: EffectDraft}
	localWrite := Spec{Effect: EffectLocalWrite}
	perm := Spec{Effect: EffectPermission}

	if d := Decide(read, nil, Flags{}, TurnUser, true); d.Answer != Allow {
		t.Fatalf("read under explainOnly = %+v, want Allow", d)
	}
	for _, spec := range []Spec{draft, localWrite, perm} {
		d := Decide(spec, nil, Flags{}, TurnUser, true)
		if d.Answer != Deny || d.Code != CodeExplainOnly || denyMessages[d.Code] == "" {
			t.Fatalf("effect %d under explainOnly = %+v, want Deny(%s)", spec.Effect, d, CodeExplainOnly)
		}
	}
}

// A tool that confirms its exact change in a native dialog (Spec.Confirms) is asked, not
// refused, after untrusted text entered the turn or the conversation. Every Deny rule still
// wins over that Ask, and a tool that does not confirm is still refused.
func TestDecideAsksAConfirmingToolAfterUntrustedText(t *testing.T) {
	write := Spec{Effect: EffectLocalWrite}
	confirming := Spec{Effect: EffectLocalWrite, Confirms: true}
	perm := Spec{Effect: EffectPermission, Confirms: true}
	untrustedSpender := []Field{{Name: "spender", Role: RoleSpender, Origin: OriginPage, Authority: AuthUntrusted}}
	for _, tc := range []struct {
		name   string
		spec   Spec
		fields []Field
		flags  Flags
		answer Answer
		code   string
	}{
		{"confirming write in a clean chat", confirming, nil, Flags{}, Allow, ""},
		{"confirming write after page text in the turn", confirming, nil, Flags{PageText: true, WebCall: true, ConvUntrusted: true}, Ask, CodePageTextInTurn},
		{"confirming write in an untrusted chat", confirming, nil, Flags{ConvUntrusted: true}, Ask, CodeUntrustedWrite},
		{"plain write after page text", write, nil, Flags{PageText: true, WebCall: true}, Deny, CodePageTextInTurn},
		{"plain write in an untrusted chat", write, nil, Flags{ConvUntrusted: true}, Deny, CodeUntrustedWrite},
		{"confirming write in explain-only mode", confirming, nil, Flags{PageText: true}, Deny, CodeExplainOnly},
		{"confirming permission with an untrusted spender", perm, untrustedSpender, Flags{PageText: true}, Deny, CodeUntrustedPermission},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Decide(tc.spec, tc.fields, tc.flags, TurnUser, tc.code == CodeExplainOnly)
			if got.Answer != tc.answer || got.Code != tc.code {
				t.Fatalf("Decide = %+v, want %v %q", got, tc.answer, tc.code)
			}
		})
	}
}
