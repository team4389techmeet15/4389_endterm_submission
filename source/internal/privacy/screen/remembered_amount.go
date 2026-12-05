package screen

import (
	"regexp"
	"strings"
)

// rememberedPayVerbs are the words that ask for a payment. A remembered amount needs one
// before it, so "Option 2" or "Summarize document 2" never binds.
var rememberedPayVerbs = map[string]bool{"pay": true, "send": true, "transfer": true}

// rememberedBlockWords stop a remembered amount anywhere in the text: a negation ("Don't pay
// Ram 5", "lol jk"), a time or a repeat ("Send 5 to Ram tomorrow", "each week"), or a unit or
// ticker outside the registry ("Pay Ram 5, in gwei"), so the number keeps its digits and the
// model asks.
var rememberedBlockWords = map[string]bool{
	"not": true, "never": true, "don't": true, "dont": true, "didn't": true, "didnt": true,
	"cancel": true, "stop": true, "without": true, "jk": true, "kidding": true, "joking": true, "no": true, "nope": true,
	"each": true, "every": true, "daily": true, "weekly": true, "monthly": true, "yearly": true,
	"today": true, "tonight": true, "tomorrow": true, "later": true, "schedule": true,
	"wei": true, "gwei": true, "btc": true, "bitcoin": true, "sats": true, "satoshi": true,
	"usdt": true, "tether": true, "dai": true, "matic": true, "pol": true, "sol": true, "bnb": true,
}

// rememberedQuestionWords open a question about the past, about facts or for advice, not a
// payment request: "Did I pay Ram 5?" and "Should I pay Ram 5?" keep their digits. "Can you
// pay Ram 5?" still binds.
var rememberedQuestionWords = map[string]bool{
	"did": true, "do": true, "does": true, "have": true, "has": true, "had": true, "was": true,
	"were": true, "how": true, "what": true, "when": true, "why": true, "which": true, "who": true,
	"should": true, "shall": true, "is": true, "are": true, "if": true, "whether": true,
}

// rememberedAmountFollowers are the words that may follow a remembered amount's digits, as in
// "Send 5 to Mohan" or "Pay Ram 5 please". Any other word may make the number a count, a
// price or an identifier ("3 tickets", "5 on Monday"), so the number stays unbound.
var rememberedAmountFollowers = map[string]bool{"to": true, "please": true, "now": true}

// PayeeHandlesRe finds the handles that name who is paid: a saved contact, a typed address, a
// person, or an ENS name. payeeHandleRe is one whole such handle.
var (
	PayeeHandlesRe = regexp.MustCompile(`\[(?:CONTACT|ADDR|PERSON|NAME)_[1-9][0-9]*\]`)
	payeeHandleRe  = regexp.MustCompile(`^` + PayeeHandlesRe.String() + `$`)
)

// rememberedDigitsRe is a plain decimal, with thousands separators in groups of three.
var rememberedDigitsRe = regexp.MustCompile(`^(?:[0-9]+|[0-9]{1,3}(?:,[0-9]{3})+)(?:\.[0-9]+)?$`)

// RememberedAmount returns the one bare number of screened user text bound to asset, the
// payment asset that the user saved to memory (DA-125, Proposed). It binds only a payment
// amount the user typed without its asset:
//   - the text holds no amount typed with an asset or a currency sign, and names no asset, no
//     currency sign and no currency word anywhere ("Pay Ram Rs. 500", "Send 5 to Ram in ETH");
//   - the text holds no negation, time, repeat or outside unit (rememberedBlockWords), and
//     does not open with a question word (rememberedQuestionWords);
//   - the text holds exactly one number, a plain decimal of at most 64 bytes;
//   - a payment verb (pay, send, transfer) comes before it, and the number either directly
//     follows a payee handle ("Pay [CONTACT_1] 5") or directly follows the verb and comes
//     before "to" and a payee handle ("Send 5 to [CONTACT_1]", never "Send 5 to me");
//   - the number is not glued to letters, not an identifier, and is followed by the end of
//     the text, punctuation other than "%", a line break, or a word in rememberedAmountFollowers.
//
// So "Pay [CONTACT_1] for the 3 tickets, 40 each.", "Pay [CONTACT_1] on Dec 5" and "Option 2"
// stay unbound.
func RememberedAmount(text string, assets []string, asset string) (TypedAmount, bool) {
	return rememberedAmount(text, assets, asset, false)
}

// RememberedAmountForSettledPayee is RememberedAmount for a text that names no payee because
// the chat already settled who is paid, as in "Pay 5." It binds only a number that directly
// follows the payment verb and ends the text or is followed by punctuation other than "%" or
// a line break, and only in a text that holds no payee handle. The caller decides that the
// chat has exactly one payee.
func RememberedAmountForSettledPayee(text string, assets []string, asset string) (TypedAmount, bool) {
	if PayeeHandlesRe.MatchString(text) {
		return TypedAmount{}, false
	}
	return rememberedAmount(text, assets, asset, true)
}

func rememberedAmount(text string, assets []string, asset string, settled bool) (TypedAmount, bool) {
	asset = strings.TrimSpace(asset)
	if asset == "" || text == "" || len(TypedAmounts(text, assets)) > 0 {
		return TypedAmount{}, false
	}
	symbols := map[string]bool{"ether": true}
	for _, a := range assets {
		symbols[strings.ToLower(strings.TrimSpace(a))] = true
	}
	toks := lexAmountTokens(text)
	for _, t := range toks {
		if t.kind == amtWord {
			if rememberedQuestionWords[t.low] {
				return TypedAmount{}, false
			}
			break
		}
	}
	at, verb := -1, -1
	for i, t := range toks {
		switch {
		case t.kind == amtFiat:
			return TypedAmount{}, false
		case t.kind == amtWord && (symbols[t.low] || amtFiatWordCodes[t.low] != "" || rememberedBlockWords[t.low]):
			return TypedAmount{}, false
		case t.kind == amtNumber || (t.kind == amtWord && t.text != "" && isAmtASCIIDigit(rune(t.text[0]))):
			// A word that starts with a digit is a glued number, such as "5k" or "10am".
			if at >= 0 {
				return TypedAmount{}, false
			}
			at = i
		case t.kind == amtWord && rememberedPayVerbs[t.low] && verb < 0:
			verb = i
		}
	}
	if at < 0 || verb < 0 || verb > at {
		return TypedAmount{}, false
	}
	t := toks[at]
	if t.kind != amtNumber || t.glued || isAmtIdentifier(toks, at) ||
		len(t.text) > maxTypedAmountBytes || !rememberedDigitsRe.MatchString(t.text) {
		return TypedAmount{}, false
	}
	var next *amtTok
	if at+1 < len(toks) {
		next = &toks[at+1]
	}
	prev := toks[at-1] // verb < at, so at >= 1
	afterPayee := prev.kind == amtHandle && payeeHandleRe.MatchString(prev.text)
	afterVerb := at-1 == verb && next != nil && next.kind == amtWord && next.low == "to" &&
		at+2 < len(toks) && toks[at+2].kind == amtHandle && payeeHandleRe.MatchString(toks[at+2].text)
	// With a settled payee, the number follows the verb and ends the clause.
	afterSettledVerb := settled && at-1 == verb && (next == nil || next.kind == amtBreak || (next.kind == amtPunct && next.text != "%"))
	if !afterPayee && !afterVerb && !afterSettledVerb {
		return TypedAmount{}, false
	}
	if next != nil {
		switch next.kind {
		case amtBreak:
		case amtPunct:
			if next.text == "%" {
				return TypedAmount{}, false
			}
		case amtWord:
			if !rememberedAmountFollowers[next.low] {
				return TypedAmount{}, false
			}
		default:
			return TypedAmount{}, false
		}
	}
	return TypedAmount{Start: t.start, End: t.end, Asset: asset}, true
}

var bareAmountAnswerRe = regexp.MustCompile(`^(?:[0-9]+(?:,[0-9]{3})*(?:\.[0-9]+)?|\.[0-9]+)$`)

// BareAmountAnswer binds a single bare numeric reply (such as "250", ".5", or "make it 6")
// to asset when the user is directly answering an open ask_user amount question whose asset
// is unambiguous (Eval #3). It refuses questions, multi-number replies, percentages, and
// identifier numbers (such as "invoice 250").
func BareAmountAnswer(text string, assets []string, asset string) (TypedAmount, bool) {
	asset = strings.TrimSpace(asset)
	if asset == "" || text == "" || strings.Contains(text, "?") || len(TypedAmounts(text, assets)) > 0 {
		return TypedAmount{}, false
	}
	symbols := map[string]bool{"ether": true}
	for _, a := range assets {
		symbols[strings.ToLower(strings.TrimSpace(a))] = true
	}
	toks := lexAmountTokens(text)
	for _, t := range toks {
		if t.kind == amtWord {
			if rememberedQuestionWords[t.low] {
				return TypedAmount{}, false
			}
			break
		}
	}
	at := -1
	for i, t := range toks {
		switch {
		case t.kind == amtFiat:
			return TypedAmount{}, false
		case t.kind == amtWord && (symbols[t.low] || amtFiatWordCodes[t.low] != "" || rememberedBlockWords[t.low]):
			return TypedAmount{}, false
		case t.kind == amtNumber || (t.kind == amtWord && t.text != "" && isAmtASCIIDigit(rune(t.text[0]))):
			if at >= 0 {
				return TypedAmount{}, false
			}
			at = i
		}
	}
	if at < 0 {
		return TypedAmount{}, false
	}
	t := toks[at]
	if t.kind != amtNumber || t.glued || isAmtIdentifier(toks, at) ||
		len(t.text) > maxTypedAmountBytes || !bareAmountAnswerRe.MatchString(t.text) {
		return TypedAmount{}, false
	}
	if at+1 < len(toks) && toks[at+1].kind == amtPunct && toks[at+1].text == "%" {
		return TypedAmount{}, false
	}
	return TypedAmount{Start: t.start, End: t.end, Asset: asset}, true
}
