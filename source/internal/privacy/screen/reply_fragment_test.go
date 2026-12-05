package screen

import (
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/privacy/vault"
)

// Model output keeps a run of six to eight phrase-list words, and loses a full phrase or ten
// list words in a window of twelve. User input and outbound text still hold a six-word run
// (spec 10.4).
func TestReplyKeepsShortWordRunsAndCutsPhrases(t *testing.T) {
	phrase, _ := canaryPhrase(t)
	words := strings.Fields(phrase)
	for n := 6; n <= 8; n++ {
		run := strings.Join(words[:n], " ")
		reply := "Your note reads: " + run + "."
		v, _ := vault.New("c")
		res, err := ScreenModelOutput(v, reply, ModelOutputOptions{TurnSeq: 1})
		if err != nil || res.Text != reply {
			t.Errorf("a %d-word run in a reply: %q, %v", n, res.Text, err)
		}

		// The same run stays held everywhere else.
		v, _ = vault.New("c")
		if _, err := ScreenUserInput(v, reply, UserOptions{TurnSeq: 1}); !errors.Is(err, ErrSecretBlocked) {
			t.Errorf("a %d-word run in user input = %v, want it held", n, err)
		}
		if !ContainsSecret(reply) {
			t.Errorf("the outbound check passed a %d-word run", n)
		}
		v, _ = vault.New("c")
		if res, err := ScreenExternalText(v, reply, ExternalOptions{TurnSeq: 1}); err != nil || strings.Contains(res.Text, run) {
			t.Errorf("a %d-word run in page text: %q, %v", n, res.Text, err)
		}
	}

	for _, tc := range []struct{ name, reply, gone string }{
		{"full phrase", "Here it is: " + phrase + " keep it.", strings.Join(words[:4], " ")},
		// The Anvil test mnemonic is the one committed phrase.
		{"anvil phrase", "Back up: test test test test test test test test test test test junk now", "test test test"},
		// Ten list words among twelve, broken up by two other words.
		{"dense window", "Words: " + strings.Join(words[:5], " ") + " xqzv " + strings.Join(words[5:10], " ") + " kplw end", strings.Join(words[5:9], " ")},
	} {
		v, _ := vault.New("c")
		res, err := ScreenModelOutput(v, tc.reply, ModelOutputOptions{TurnSeq: 1})
		if err != nil || !strings.Contains(res.Text, RedactedSecretMarker) || strings.Contains(res.Text, tc.gone) {
			t.Errorf("%s in a reply: %q, %v", tc.name, res.Text, err)
		}
	}
}
