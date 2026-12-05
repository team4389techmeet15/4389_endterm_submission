package thread

import (
	"context"
	"testing"

	"accesslayer/internal/privacy/vault"
)

// Reference codes join the detector path only: without a detector the text passes the
// deterministic screen, and with one they mask even when the detector finds nothing.
func TestReferenceCodesNeedTheDetector(t *testing.T) {
	ctx := context.Background()
	const text = "Pay 5 USDC to settle INV-2027-4940 today"

	c, _ := openDetectThread(t, nil, false)
	if res, err := c.ScreenNewUserTurn(ctx, 1, text, UserTurn{}); err != nil || res.Text != text {
		t.Fatalf("without a detector = %q, %v", res.Text, err)
	}

	c, _ = openDetectThread(t, &lexiconDetector{surfaces: map[string]vault.Kind{}}, true)
	res, err := c.ScreenNewUserTurn(ctx, 1, text, UserTurn{})
	if err != nil || res.Text != "Pay 5 USDC to settle [ACCOUNT_1] today" {
		t.Fatalf("with a detector that finds nothing = %q, %v", res.Text, err)
	}
}
