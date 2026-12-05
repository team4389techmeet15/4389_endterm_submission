package app

import (
	"context"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/turn"
)

// A health factor condition is a one-time check that the user types with a lending action,
// such as "borrow 3 USDC if my health factor is above 1.5". Go reads the health factor of
// the user's own position before it builds the action and refuses the action when the
// condition does not hold. It is not an on-chain condition and not a background watcher.

// healthOps maps the condition operators to their words.
var healthOps = map[string]string{"gt": "above", "gte": "at least", "lt": "below", "lte": "at most"}

// healthFactorArgument is the schema of a health factor limit: a plain decimal.
const healthFactorArgument = `{"type":"string","maxLength":25}`

// healthConditionWords tells the model how to pass a condition.
const healthConditionWords = " health_op/health_factor: run only if the health factor meets it."

type healthCondKey struct{}

// healthCond is a parsed condition and, once checked, the value it saw.
type healthCond struct {
	Op, Limit string
	Seen      string // the checked health factor with two decimals, or "none" without debt
}

// parseHealthCond returns nil when the call has no condition.
func parseHealthCond(op, limit string) (*healthCond, error) {
	op, limit = strings.TrimSpace(op), strings.TrimSpace(limit)
	if op == "" && limit == "" {
		return nil, nil
	}
	if _, ok := healthOps[op]; !ok || !plainDecimal.MatchString(limit) {
		return nil, turn.RecoverableError{Code: "invalid_condition", Data: map[string]any{"health_op": []string{"gt", "gte", "lt", "lte"}, "health_factor": "a decimal such as 1.5"}}
	}
	return &healthCond{Op: op, Limit: limit}, nil
}

// checkHealthCond compares factor (1e18 scale; nil when the position has no debt) with c.
// Without debt the health factor has no finite value, so only an above or at-least
// condition holds.
func checkHealthCond(c *healthCond, venue string, factor *big.Int) error {
	if c == nil {
		return nil
	}
	ok := c.Op == "gt" || c.Op == "gte"
	c.Seen = "none"
	if factor != nil {
		limit, err := decimalToBase(c.Limit, 18)
		if err != nil {
			return turn.RecoverableError{Code: "invalid_condition", Data: map[string]string{"health_factor": c.Limit}}
		}
		cmp := factor.Cmp(limit)
		ok = map[string]bool{"gt": cmp > 0, "gte": cmp >= 0, "lt": cmp < 0, "lte": cmp <= 0}[c.Op]
		c.Seen = trimDecimals(formatBaseString(factor.String(), 18), 2)
	}
	if !ok {
		return turn.RecoverableError{Code: "condition_not_met", Data: map[string]string{
			"venue": venue, "health_factor": c.Seen, "condition": healthOps[c.Op] + " " + c.Limit, "result": "Nothing was sent."}}
	}
	return nil
}

// healthCondFrom returns the condition a Wallet or chat call put in ctx, if any.
func healthCondFrom(ctx context.Context) *healthCond {
	c, _ := ctx.Value(healthCondKey{}).(*healthCond)
	return c
}

// healthCondText is the review line of a checked condition.
func healthCondText(c *healthCond) string {
	if c == nil {
		return ""
	}
	return fmt.Sprintf("Checked once before this review: your health factor is %s; you asked for %s %s. ", c.Seen, healthOps[c.Op], c.Limit)
}
