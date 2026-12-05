package app

import (
	"errors"
	"testing"

	"accesslayer/internal/turn"
)

// Model-facing errors use fixed text even if the app error contains private data.
func TestModelErrorTextKeepsOnlySafeMessages(t *testing.T) {
	cases := []struct {
		err  *APIError
		want string
	}{
		{NewError("position_not_empty", "This position holds 193.1876 USDC."), "Remove all liquidity to collect the tokens. Close the empty position afterwards."},
		{NewError("delegate_fee_funds", "The grant delegate 0x1234567890abcdef needs ETH."), ""},
		{NewError("wallet_wrong_chain", "Send to 0xAbCdEf0123456789 first."), "Switch the browser wallet to the active RPC network, or select an RPC profile on the wallet's network."},
		{NewError("repay_exceeds_debt", "Your debt is about 193.1876 USDC."), "The amount exceeds the current debt. Ask to repay all, or use a smaller amount."},
		{NewError("unknown_error", "Your balance is 193.1876 USDC."), ""},
		{NewError("lookalike_contact", "This address looks like the saved contact Alice."), ""},
		{NewError("internal_error", "an internal error occurred"), ""},
	}
	for _, c := range cases {
		var rec turn.RecoverableError
		if !errors.As(recoverableAPI(c.err), &rec) || rec.Result().Message != c.want || rec.Code != c.err.Code {
			t.Errorf("recoverableAPI(%s) = %+v, want message %q", c.err.Code, rec.Result(), c.want)
		}
	}
}
