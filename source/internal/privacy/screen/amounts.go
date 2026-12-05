package screen

import (
	"errors"
	"fmt"
	"strings"

	"accesslayer/internal/privacy/vault"
)

// maxTypedAmountBytes is the longest digit run the vault keeps as a typed amount.
const maxTypedAmountBytes = 64

var (
	// ErrAmountTooLong is returned when a typed amount has more digits than the vault keeps.
	ErrAmountTooLong = errors.New("screen: a typed amount is longer than 64 bytes")
	errAmountSpan    = errors.New("screen: invalid typed amount span")
)

// MaskTypedAmounts records each typed amount of screened user text in v with its bindings
// (RecordTypedAmounts) and replaces its digits with the trusted [AMT_N] handle, and equal
// digits share the conversation's handle for them. toInput maps each byte offset of masked,
// and its end, to an offset in text, and refs lists the handles in amount order.
// On error the vault may hold part of the handles, so the caller restores it.
func MaskTypedAmounts(v *vault.Vault, text string, amounts []TypedAmount, turnSeq int, nowMs int64) (masked string, toInput []int, refs []vault.TrustedRef, err error) {
	refs, err = RecordTypedAmounts(v, text, amounts, false, turnSeq, nowMs)
	if err != nil {
		return "", nil, nil, err
	}
	var out strings.Builder
	var edits []replaced
	pos := 0
	for i, a := range amounts {
		out.WriteString(text[pos:a.Start])
		out.WriteString(refs[i].Handle())
		edits = append(edits, replaced{a.Start, a.End, len(refs[i].Handle())})
		pos = a.End
	}
	out.WriteString(text[pos:])
	masked = out.String()
	return masked, spliceMap(len(text), len(masked), edits), refs, nil
}

// RecordTypedAmounts records the digits of each typed amount of screened user text in v as a
// trusted typed amount with what the user typed around them (vault.TypedBinding), and leaves
// the text as it is. bindingsOnly marks new records as held only for their bindings, for a
// mode where the model sees the digits (vault.AmountMeta.BindingsOnly). The amounts must be
// in text order and must not overlap each other or a handle. It returns the handles in
// amount order.
// On error the vault may hold part of the handles, so the caller restores it.
func RecordTypedAmounts(v *vault.Vault, text string, amounts []TypedAmount, bindingsOnly bool, turnSeq int, nowMs int64) ([]vault.TrustedRef, error) {
	if v == nil {
		return nil, ErrNilVault
	}
	markers := vault.MarkerRe.FindAllStringIndex(text, -1)
	refs := make([]vault.TrustedRef, 0, len(amounts))
	pos := 0
	for _, s := range amounts {
		a, b := s.Start, s.End
		if a < pos || b <= a || b > len(text) {
			return nil, fmt.Errorf("%w: [%d,%d)", errAmountSpan, a, b)
		}
		for _, m := range markers {
			if a < m[1] && m[0] < b {
				return nil, fmt.Errorf("%w: [%d,%d) overlaps a handle", errAmountSpan, a, b)
			}
		}
		if b-a > maxTypedAmountBytes {
			return nil, ErrAmountTooLong
		}
		ref, err := v.RecordTypedAmount(text[a:b], vault.TypedBinding{Asset: s.Asset, Fiat: s.Fiat, Pasted: s.Pasted}, bindingsOnly, turnSeq, nowMs)
		if err != nil {
			return nil, err
		}
		refs = append(refs, ref)
		pos = b
	}
	return refs, nil
}
