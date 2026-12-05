package app

import (
	"errors"
	"testing"

	"accesslayer/internal/core"
	"accesslayer/internal/privacy/thread"
	"accesslayer/internal/store"
)

// IP6: a simulate and then a draft of "$50 of ETH" to each of two recipients in one turn try
// the same amounts against the same hidden balance, so they cost 3 probes (two transfers and
// their total) instead of 6. The same dollars in a later turn convert at a new price and count
// again, and a search over new amounts still stops at the cap while a paid repeat stays free.
func TestRepeatedTriesChargeTheProbeBudgetOnce(t *testing.T) {
	ctx := t.Context()
	var tf toolFailure
	env := paymentEnv{profile: store.RPCProfile{ChainID: core.Sepolia}, sender: core.Address{0x01}}
	t.Run("repeat", func(t *testing.T) {
		s, h, _, _ := newCalcScope(t, thread.ModeHostedStrict, "Send $50 of ETH to %s")
		try := func(b *resultBuilder) error {
			legs := make([]string, 2)
			for i, to := range []string{"[ADDR_1]", "[ADDR_2]"} {
				legs[i] = b.probeKey(env, "transfer", to, "[AMT_99]", "ETH", "USD")
				if err := b.chargeProbeOnce(ctx, h.store, legs[i], "[AMT_99]", "ETH", "USD"); err != nil {
					return err
				}
			}
			return b.chargeBatch(ctx, h.store, legs)
		}
		for i := range 2 {
			if err := try(s.out); err != nil || probesCharged(t, h.store) != 3 {
				t.Fatalf("try %d: %v, %d charged, want 3", i+1, err, probesCharged(t, h.store))
			}
		}
		later := newResultBuilder(thread.ModeHostedStrict, s.privacy, s.seq+1)
		if err := try(later); !errors.As(err, &tf) || tf.code != failProbeLimit.code || probesCharged(t, h.store) != probeLimit {
			t.Fatalf("later turn: %v, %d charged, want probe_limit at %d", err, probesCharged(t, h.store), probeLimit)
		}
	})
	t.Run("search", func(t *testing.T) {
		s, h, _, _ := newCalcScope(t, thread.ModeHostedStrict, "Send ETH to %s")
		try := func(amount string) error {
			return s.out.chargeProbeOnce(ctx, h.store, s.out.probeKey(env, "transfer", "[ADDR_1]", amount, "ETH", ""), amount, "ETH", "")
		}
		for _, amount := range []string{"[AMT_91]", "[AMT_92]", "[AMT_93]", "[AMT_94]", "[AMT_95]"} {
			if err := try(amount); err != nil {
				t.Fatalf("%s: %v", amount, err)
			}
		}
		if err := try("[AMT_96]"); !errors.As(err, &tf) || tf.code != failProbeLimit.code {
			t.Fatalf("sixth new amount = %v, want probe_limit", err)
		}
		if err := try("[AMT_93]"); err != nil {
			t.Fatalf("paid repeat at the cap = %v, want free", err)
		}
	})
}

// A conversation is tied to no network and no wallet, so the same try on another chain or
// from another wallet tries another hidden balance and counts again.
func TestProbeTryCountsAgainOnAnotherChainOrWallet(t *testing.T) {
	ctx := t.Context()
	s, h, _, _ := newCalcScope(t, thread.ModeHostedStrict, "Send ETH to %s")
	base := paymentEnv{profile: store.RPCProfile{ChainID: core.Sepolia}, sender: core.Address{0x01}}
	otherChain, otherWallet := base, base
	otherChain.profile.ChainID = core.ChainID(31337)
	otherWallet.sender = core.Address{0x02}
	for i, env := range []paymentEnv{base, base, otherChain, otherWallet, otherWallet} {
		test := s.out.probeKey(env, "transfer", "[ADDR_1]", "[AMT_91]", "ETH", "")
		if err := s.out.chargeProbeOnce(ctx, h.store, test, "[AMT_91]", "ETH", ""); err != nil {
			t.Fatalf("try %d: %v", i+1, err)
		}
		if want := []int{1, 1, 2, 3, 3}[i]; probesCharged(t, h.store) != want {
			t.Fatalf("try %d: %d charged, want %d", i+1, probesCharged(t, h.store), want)
		}
	}
}
