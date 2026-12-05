// Package guard implements the role-aware privacy gate (DA-16) over
// internal/privacy/secret:
//   - User input is hard-blocked when any secret, possible seed-phrase
//     fragment, or recognizable Ethereum address literal is detected.
//   - Provider/assistant outputs are sanitized for secrets before WebView
//     publication or persistence while preserving ordinary example Ethereum
//     addresses for readable display.
package guard

import (
	"context"
	"strings"
	"unicode/utf8"

	"github.com/ethereum/go-ethereum/common"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/secret"
)

// Decision reports whether user input was blocked and the masked category
// shown to the user without echoing sensitive text.
type Decision struct {
	Blocked  bool
	Category string
	Message  string
}

// Config configures a Guard.
type Config struct {
	// KnownAddress optionally reports whether a derived Ethereum address matches
	// a locally known account so a 64-hex private key is never mistaken for a
	// transaction hash. May be nil.
	KnownAddress func(core.Address) bool
	// KnownLocalTx optionally reports with zero network calls whether a canonical
	// lowercase 0x-prefixed 64-hex string matches a locally recorded receipt hash.
	// May be nil.
	KnownLocalTx func(canonicalTxHash string) bool
}

// Guard enforces the role-aware chat privacy policy (DA-16).
type Guard struct {
	knownAddress func(core.Address) bool
	knownLocalTx func(string) bool
}

// New constructs a Guard.
func New(cfg Config) *Guard {
	return &Guard{knownAddress: cfg.KnownAddress, knownLocalTx: cfg.KnownLocalTx}
}

func (g *Guard) knownFn() secret.Known {
	if g == nil || g.knownAddress == nil {
		return nil
	}
	var cache map[common.Address]bool
	return func(addr common.Address) bool {
		if cache == nil {
			cache = make(map[common.Address]bool, 4)
		}
		if hit, ok := cache[addr]; ok {
			return hit
		}
		res := g.knownAddress(core.Address(addr))
		cache[addr] = res
		return res
	}
}

// CheckUserInput inspects raw user chat text before any persistence, logging,
// or model egress. It hard-blocks detected secrets, possible seed-phrase
// fragments, and recognizable 20-byte Ethereum address literals.
func (g *Guard) CheckUserInput(ctx context.Context, text string) (Decision, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return Decision{}, err
		}
	}
	if !utf8.ValidString(text) {
		return Decision{
			Blocked:  true,
			Category: "invalid_text",
			Message:  "Message contains invalid text encoding and was not sent.",
		}, nil
	}

	if fs := secret.Find(text, g.knownFn()); len(fs) > 0 {
		filtered := g.filterKnownLocalTx(text, fs)
		if len(filtered) > 0 {
			kind := highestPriorityKind(filtered)
			return Decision{
				Blocked:  true,
				Category: string(kind),
				Message:  messageForKind(kind),
			}, nil
		}
	}
	if secret.ContainsCardCredential(text) {
		return Decision{
			Blocked:  true,
			Category: "card_credential",
			Message:  "Blocked before sending: message appears to contain a payment card number, PIN or security code. Remove it before retrying.",
		}, nil
	}
	if secret.Hold(text) {
		return Decision{
			Blocked:  true,
			Category: string(secret.PossiblePhrase),
			Message:  messageForKind(secret.PossiblePhrase),
		}, nil
	}
	if fs := secret.FindAddresses(text); len(fs) > 0 {
		return Decision{
			Blocked:  true,
			Category: string(secret.AddressLiteral),
			Message:  messageForKind(secret.AddressLiteral),
		}, nil
	}
	return Decision{Blocked: false}, nil
}

// SanitizeOutput removes secret-like patterns from provider/assistant text
// before WebView publication or persistence, while keeping ordinary example
// Ethereum addresses intact for readable display.
func (g *Guard) SanitizeOutput(text string) string {
	if text == "" {
		return ""
	}
	out, _ := secret.RedactSecrets(text, g.knownFn())
	return out
}

func highestPriorityKind(fs []secret.Finding) secret.SecretKind {
	best := fs[0].Kind
	bestRank := kindPriority(best)
	for _, f := range fs[1:] {
		if r := kindPriority(f.Kind); r < bestRank {
			best = f.Kind
			bestRank = r
		}
	}
	return best
}

func kindPriority(k secret.SecretKind) int {
	switch k {
	case secret.SeedPhrase:
		return 1
	case secret.SLIP39Share:
		return 2
	case secret.PrivateKey:
		return 3
	case secret.Keystore:
		return 4
	case secret.ExtendedPrivate:
		return 5
	case secret.WIF:
		return 6
	case secret.APIKey:
		return 7
	case secret.LabeledSecret:
		return 8
	case secret.ExtendedPublic:
		return 9
	case secret.UnclearHex:
		return 10
	default:
		return 99
	}
}

func (g *Guard) filterKnownLocalTx(text string, fs []secret.Finding) []secret.Finding {
	if g == nil || g.knownLocalTx == nil {
		return fs
	}
	out := make([]secret.Finding, 0, len(fs))
	for _, f := range fs {
		if f.Kind == secret.UnclearHex {
			if rawSpan, unaltered := secret.FoldedSpanRaw(text, f.Start, f.End); unaltered {
				if canon, ok := canonical64Hex(rawSpan); ok && g.knownLocalTx(canon) {
					continue
				}
			}
		}
		out = append(out, f)
	}
	return out
}

func canonical64Hex(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if len(s) == 66 && (strings.HasPrefix(s, "0x") || strings.HasPrefix(s, "0X")) {
		s = s[2:]
	}
	if len(s) != 64 {
		return "", false
	}
	for i := 0; i < 64; i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return "", false
		}
	}
	return "0x" + strings.ToLower(s), true
}

func messageForKind(kind secret.SecretKind) string {
	switch kind {
	case secret.SeedPhrase, secret.SLIP39Share:
		return "Blocked before sending: message appears to contain a recovery phrase. Remove it before retrying."
	case secret.PossiblePhrase:
		return "Blocked before sending: message looks like part of a recovery phrase. Rephrase or remove recovery words before retrying."
	case secret.PrivateKey, secret.Keystore, secret.ExtendedPrivate, secret.WIF:
		return "Blocked before sending: message appears to contain a private key or wallet secret. Remove it before retrying."
	case secret.ExtendedPublic:
		return "Blocked before sending: message appears to contain an extended public key (xpub), which exposes all derived wallet addresses. Remove it before retrying."
	case secret.UnclearHex:
		return "Blocked before sending: message contains a 64-character hex value that could be a private key. Use the Wallet transaction lookup field to inspect external transaction hashes."
	case secret.APIKey, secret.LabeledSecret:
		return "Blocked before sending: message appears to contain an API key, password, or credential. Remove it before retrying."
	case secret.AddressLiteral:
		return "Blocked before sending: message contains an Ethereum address. This version does not send addresses to the model; remove it and try again. Balances for your wallet or a watched address are on the Wallet page."
	default:
		return "Blocked before sending: message triggered the privacy guard. Remove sensitive material and retry."
	}
}
