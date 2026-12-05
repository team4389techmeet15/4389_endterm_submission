package observe

import (
	"testing"

	"accesslayer/internal/chain"
	"accesslayer/internal/core"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
)

func TestReplacementKinds(t *testing.T) {
	k := makeKey(t, "replacement-kinds-key")
	from := core.Address(crypto.PubkeyToAddress(k.PublicKey))
	to := common.HexToAddress("0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")
	elsewhere := common.HexToAddress("0x90F79bf6EB2c4f870365E785982E1f101E93b906")
	expected := chain.Payload{ChainID: core.Anvil, From: from, To: core.Address(to), Value: core.UnitsFromUint64(500)}

	spedUp := makeSignedTx(t, k, core.Anvil, 5, to, 500, nil, 21000, 25_000_000_000, 3_000_000_000)
	cancel := makeSignedTx(t, k, core.Anvil, 5, common.Address(from), 0, nil, 21000, 30_000_000_000, 4_000_000_000)
	other := makeSignedTx(t, k, core.Anvil, 5, elsewhere, 500, nil, 21000, 30_000_000_000, 4_000_000_000)
	for name, tc := range map[string]struct {
		got, want ReplacementKind
	}{
		"same payload, higher fee": {ClassifyReplacementKind(expected, spedUp, from), SpedUp},
		"zero-value self-send":     {ClassifyReplacementKind(expected, cancel, from), CancelledInWallet},
		"transfer elsewhere":       {ClassifyReplacementKind(expected, other, from), ReplacedByOther},
		"no transaction":           {ClassifyReplacementKind(expected, nil, from), ReplacedByOther},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %q, want %q", name, tc.got, tc.want)
		}
	}
}

func TestSelfSendWithDataIsNotCancel(t *testing.T) {
	k := makeKey(t, "replacement-self-data-key")
	from := core.Address(crypto.PubkeyToAddress(k.PublicKey))
	to := common.HexToAddress("0x3C44CdDdB6a900fa2b585dd299e03d12FA4293BC")
	expected := chain.Payload{ChainID: core.Anvil, From: from, To: core.Address(to), Value: core.UnitsFromUint64(500)}

	withData := makeSignedTx(t, k, core.Anvil, 5, common.Address(from), 0, []byte{0xe9, 0xae, 0x5c, 0x53}, 60000, 30_000_000_000, 4_000_000_000)
	if got := ClassifyReplacementKind(expected, withData, from); got != ReplacedByOther {
		t.Fatalf("self-call with data = %q, want %q", got, ReplacedByOther)
	}
	withValue := makeSignedTx(t, k, core.Anvil, 5, common.Address(from), 1, nil, 21000, 30_000_000_000, 4_000_000_000)
	if got := ClassifyReplacementKind(expected, withValue, from); got != ReplacedByOther {
		t.Fatalf("self-send with value = %q, want %q", got, ReplacedByOther)
	}
}
