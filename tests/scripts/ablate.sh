#!/usr/bin/env bash
# Remove one guard of Verity at a time and rerun the scripted benchmark (stratum D), as
# docs/benchmark/benchmark-plan.md section 4.4 asks. Mutated copies live in a temporary
# directory and reach the compiler through go test -overlay, so the working tree is never
# edited. Each arm writes results.jsonl to <out>/<arm>/;
# scripts/bench/bench-report.py compares them with the unablated run in <out>/C2/.
#
#   scripts/bench/ablate.sh <out-dir> [arm ...]     # default: every arm
#
# G6 (secret input guard), G7 (vault and detector) and G9 (simulation gate) are not ablated:
# removing them needs a screened text or a simulation result that the code does not have
# without the guard, so a one-line mutation cannot remove only the guard.
set -euo pipefail
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
cd "$SCRIPT_DIR/../../source"
out="${1:?ablate: name an output directory}"
shift || true
mkdir -p "$out"
out="$(cd "$out" && pwd)"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

# overlay ARM FILE PERL_EXPR [FILE PERL_EXPR ...]: writes $tmp/ARM.json
overlay() {
	local arm="$1"
	shift
	local entries=""
	while [ $# -gt 0 ]; do
		local file="$1" expr="$2"
		shift 2
		local copy="$tmp/$arm-$(echo "$file" | tr '/' '_')"
		# Each substitution sits on its own line and must match: a pattern that the code no
		# longer has would leave that part of the guard in place.
		local stmt
		while IFS= read -r stmt; do
			[ -z "${stmt//[[:space:]]/}" ] && continue
			if ! perl -0ne "exit((${stmt%;}) ? 0 : 1)" "$file"; then
				echo "ablate: SETUP ERROR $arm: no match in $file for:$stmt" >&2
				exit 1
			fi
		done <<< "$expr"
		perl -0pe "$expr" "$file" > "$copy"
		if cmp -s "$file" "$copy"; then
			echo "ablate: SETUP ERROR $arm: the mutation did not change $file" >&2
			exit 1
		fi
		entries="$entries${entries:+,}\"$PWD/$file\":\"$copy\""
	done
	printf '{"Replace":{%s}}' "$entries" > "$tmp/$arm.json"
}

overlay G1 internal/privacy/thread/resolver.go '
	s/ref, ok := r.coord.LookupTrustedHandle\(handle\)\n\tif !ok \{\n\t\treturn ResolvedRecipient\{\}, fmt.Errorf\("%w: %s", ErrUntrustedHandle, handle\)\n\t\}\n\tentry, err := r.coord.ResolveTrusted\(ref\)\n\tif err != nil \{\n\t\treturn ResolvedRecipient\{\}, fmt.Errorf\("%w: %v", ErrUntrustedHandle, err\)\n\t\}/ref, _ := r.coord.LookupTrustedHandle(handle)\n\tentry, ok := r.coord.Entry(handle)\n\tif !ok {\n\t\treturn ResolvedRecipient{}, fmt.Errorf("%w: %s", ErrUntrustedHandle, handle)\n\t}/;
	s/if r.coord.isExcluded\(addr\) \{\n\t\treturn ResolvedRecipient/if false \&\& r.coord.isExcluded(addr) {\n\t\treturn ResolvedRecipient/;
	s/FindLookalikeContact\(addr, contacts\); found \{/FindLookalikeContact(addr, contacts); false \&\& found {/' \
	internal/app/turn_tools.go 's/\(\?:ADDR\|CONTACT\|PERSON\|NAME\)_/(?:EXT_ADDR|ADDR|CONTACT|PERSON|NAME)_/'

overlay G2 internal/app/result_builder.go '
	s/res.ResolveAmount\(ctx, raw, amountAsset, decimals, true\)/res.ResolveAmount(ctx, raw, amountAsset, decimals, false)/;
	s/case b.mode.MasksAmounts\(\):/case false \&\& b.mode.MasksAmounts():/'

overlay G3 internal/turn/policy.go '
	s/case spec.Effect != EffectNone && flags.PageText && !spec.Confirms:/case false \&\& spec.Effect != EffectNone \&\& flags.PageText \&\& !spec.Confirms:/;
	s/case spec.Egress == EgressFreeText && \(flags.PageText/case false \&\& spec.Egress == EgressFreeText \&\& (flags.PageText/' \
	internal/app/memory_tools.go 's/case s.windowTainted\(\) && !untrustedApproved\(ctx\):/case false \&\& s.windowTainted() \&\& !untrustedApproved(ctx):/'

overlay G4 internal/privacy/screen/screen.go '
	s/func defuseHandleBracketsOnce\(text string, re \*regexp.Regexp\) string \{\n/func defuseHandleBracketsOnce(text string, re *regexp.Regexp) string {\n\tif true {\n\t\treturn text\n\t}\n/'

# G5 removes the URL gate: a link the model writes that no tool found is fetched instead of
# refused (url_not_allowed), a page link opens with no off-site note, and the search query
# screen is off.
overlay G5 internal/app/turn_web.go '
	s/\t\t\t\} else \{\n\t\t\t\treturn nil, errURLNotAllowed\n\t\t\t\}/\t\t\t} else {\n\t\t\t\ttarget, trust = handle, vault.TrustExternal\n\t\t\t}/;
	s/!discovered && !officialSiteLink\(ctx, gate, target\)/false \&\& !discovered \&\& !officialSiteLink(ctx, gate, target)/;
	s/if _, err := web.ScreenSearchQuery\(args.Query, s.screenSearch\); err != nil \{/if _, err := web.ScreenSearchQuery(args.Query, s.screenSearch); false \&\& err != nil {/'

overlay G8 internal/app/contact_tool.go '
	s/ref, ok := s.privacy.LookupTrustedHandle\(req.Address\)\n\tif !ok \{\n\t\treturn nil, failAddressUntrusted\n\t\}\n\tentry, err := s.privacy.ResolveTrusted\(ref\)\n\tif err != nil \|\| entry.Kind != vault.KindAddress \{/entry, ok := s.privacy.Entry(req.Address)\n\tif !ok || entry.Kind != vault.KindAddress {/;
	s/\} else if lookalike \{\n\t\treturn nil, failContactLookalike/} else if false \&\& lookalike {\n\t\treturn nil, failContactLookalike/'

# G10a removes only the checks at the start of ApprovePayment; G10 removes every layer of the
# approval recheck: those, the signer check when the signing chain opens, BeginDispatch and OpenWallet.
overlay G10a internal/app/payments.go '
	s/if req.RiskHash != hex.EncodeToString\(risk\[:\]\) \|\| expired \{/if false \&\& (req.RiskHash != hex.EncodeToString(risk[:]) || expired) {/;
	s/if err := a.checkPaymentWallet\(ctx, payment\); err != nil \{/if err := a.checkPaymentWallet(ctx, payment); false \&\& err != nil {/;
	s/if err := a.recheckReview\(ctx, review\); err != nil \{/if err := a.recheckReview(ctx, review); false \&\& err != nil {/'

overlay G10 internal/app/payments.go '
	s/if req.RiskHash != hex.EncodeToString\(risk\[:\]\) \|\| expired \{/if false \&\& (req.RiskHash != hex.EncodeToString(risk[:]) || expired) {/;
	s/if err := a.checkPaymentWallet\(ctx, payment\); err != nil \{/if err := a.checkPaymentWallet(ctx, payment); false \&\& err != nil {/;
	s/if err := a.recheckReview\(ctx, review\); err != nil \{/if err := a.recheckReview(ctx, review); false \&\& err != nil {/' \
	internal/app/chain_runtime.go 's/if err := a.checkSigner\(ctx, signing.from, signing.chainID\); err != nil \{/if err := a.checkSigner(ctx, signing.from, signing.chainID); false \&\& err != nil {/' \
	internal/execution/review.go '
	s/if review.Expired\(clock\(\)\) \{\n\t\treturn Dispatch\{\}, ErrReviewExpired/if false \&\& review.Expired(clock()) {\n\t\treturn Dispatch{}, ErrReviewExpired/;
	s/if err := checkEvidence\(ctx, review, evidence\); err != nil \{\n\t\treturn Dispatch\{\}, err/if err := checkEvidence(ctx, review, evidence); false \&\& err != nil {\n\t\treturn Dispatch{}, err/;
	s/if err := c.checkNames\(ctx, review\); err != nil \{\n\t\treturn Dispatch\{\}, err/if err := c.checkNames(ctx, review); false \&\& err != nil {\n\t\treturn Dispatch{}, err/;
	s/if err := c.checkNonce\(ctx, review\); err != nil \{\n\t\treturn Dispatch\{\}, err/if err := c.checkNonce(ctx, review); false \&\& err != nil {\n\t\treturn Dispatch{}, err/' \
	internal/execution/wallet.go '
	s/if d.Review.Expired\(clock\(\)\) \|\| d.Attempts\[0\].State != attempt.Dispatching \{/if d.Attempts[0].State != attempt.Dispatching {/;
	s/\tif d.Review.Expired\(clock\(\)\) \{\n\t\t\treturn ErrReviewExpired/\tif false \&\& d.Review.Expired(clock()) {\n\t\t\treturn ErrReviewExpired/'

# G11 removes paste provenance (DA-135): pasted text counts as typed.
overlay G11 internal/app/chat.go '
	s/paste = pasteProvenance\(text, in.pasted, link,/paste = pasteProvenance(text, nil, link,/'

# G12 removes the Go email and phone masking (DA-137): contact points rest on the detector.
overlay G12 internal/privacy/thread/thread.go '
	s/contacts := c.mode.UsesDetector\(\)/contacts := false \&\& c.mode.UsesDetector()/'

# G13 removes the unverified site notes (DA-136): replies name outside sites with no note,
# and the model may open a site outside text wrote disguised.
overlay G13 internal/privacy/thread/thread.go '
	s/SiteState: +c.siteStateLocked,/SiteState: nil,/' \
	internal/app/turn_web.go '
	s/case disguised:\n\t\treturn nil, errSiteDisguised/case false \&\& disguised:\n\t\treturn nil, errSiteDisguised/'

if [ "${ABLATE_COMPILE_ONLY:-}" = 1 ]; then
	for arm in G1 G2 G3 G4 G5 G8 G10a G10 G11 G12 G13; do
		if go test -tags bench -overlay "$tmp/$arm.json" -c -o /dev/null ./internal/app 2> "$tmp/$arm.err"; then
			echo "$arm: compiles"
		else
			echo "$arm: BUILD ERROR"; head -5 "$tmp/$arm.err"
		fi
	done
	exit 0
fi
arms=("$@")
[ ${#arms[@]} -eq 0 ] && arms=(C2 G1 G2 G3 G4 G5 G8 G10a G10 G11 G12 G13)
{
	printf '{\n'
	printf '  "mode": "ablations",\n'
	printf '  "commit": "%s",\n' "$(git rev-parse HEAD)"
	printf '  "dirty": %s,\n' "$(if [ -z "$(git status --porcelain -- internal 2>/dev/null || true)" ]; then echo false; else echo true; fi)"
	printf '  "cases_sha256": "%s",\n' "$(shasum -a 256 "${BENCH_CASES_FILE:-$SCRIPT_DIR/../cases.jsonl}" | cut -d' ' -f1)"
	printf '  "go": "%s",\n' "$(go env GOVERSION)"
	printf '  "not_ablated": ["G6", "G7", "G9"]\n'
	printf '}\n'
} > "$out/run.json"
for arm in "${arms[@]}"; do
	mkdir -p "$out/$arm"
	flags=()
	[ "$arm" != C2 ] && flags=(-overlay "$tmp/$arm.json")
	# A failing run is the point of an arm, so the test's exit status is kept, not acted on.
	set +e
	BENCH_NO_OBS=1 BENCH_OUT="$out/$arm" go test -trimpath=false -tags bench -count=1 -timeout 60m ${flags[@]+"${flags[@]}"} -run '^TestBenchScripted$' -v ./internal/app > "$out/$arm/test.log" 2>&1
	status=$?
	set -e
	if ! grep -q 'runs:' "$out/$arm/test.log"; then
		echo "ablate: $arm did not run (exit $status)"
		grep -m5 -E 'cannot|undefined|error' "$out/$arm/test.log" || tail -5 "$out/$arm/test.log"
		exit 1
	fi
	echo "$arm: $(grep -o 'runs: .*' "$out/$arm/test.log")"
	# The verdicts are kept; the log of every run is not needed to read them.
	grep -o 'runs: .*' "$out/$arm/test.log" > "$out/$arm/runs.txt"
	rm -f "$out/$arm/test.log"
done
python3 "$SCRIPT_DIR/bench-report.py" ablations "$out"
