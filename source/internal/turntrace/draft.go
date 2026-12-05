package turntrace

import (
	"encoding/json"

	"accesslayer/internal/store"
)

// callDraftSnapshot is the part of a call draft's snapshot (internal/app/call_drafts.go)
// that a trace reads: the action, the chain, the decoded kind of each reviewed call, and the
// expected effects. Amounts and addresses are decoded only to be counted.
type callDraftSnapshot struct {
	CallDraft *struct {
		Action   string
		ChainID  uint64
		Expected struct {
			Credits      []json.RawMessage
			Debits       []json.RawMessage
			Views        []json.RawMessage
			NativeDebit  *json.Number
			NativeCredit *json.Number
		}
		Review struct {
			Call struct {
				Decoded *struct{ Kind string }
			}
			Batch *struct {
				Calls []struct {
					Decoded *struct{ Kind string }
				}
			}
		}
	} `json:"call_draft"`
}

// draftShape returns the content-free shape of a call draft, nil for a payment draft or a
// snapshot it cannot read.
func draftShape(d *store.Draft) *DraftShape {
	if d == nil {
		return nil
	}
	var snap callDraftSnapshot
	if json.Unmarshal(d.Snapshot, &snap) != nil || snap.CallDraft == nil {
		return nil
	}
	cd := snap.CallDraft
	out := &DraftShape{Action: token(cd.Action), ChainID: cd.ChainID, Calls: []string{}, Effects: Effects{
		Credits: len(cd.Expected.Credits), Debits: len(cd.Expected.Debits), Views: len(cd.Expected.Views),
		NativeDebit:  cd.Expected.NativeDebit != nil && cd.Expected.NativeDebit.String() != "0",
		NativeCredit: cd.Expected.NativeCredit != nil && cd.Expected.NativeCredit.String() != "0",
	}}
	kind := func(k *struct{ Kind string }) string {
		if k == nil {
			return Other
		}
		return token(k.Kind)
	}
	if b := cd.Review.Batch; b != nil {
		for _, c := range b.Calls {
			out.Calls = append(out.Calls, kind(c.Decoded))
		}
	} else {
		out.Calls = append(out.Calls, kind(cd.Review.Call.Decoded))
	}
	return out
}
