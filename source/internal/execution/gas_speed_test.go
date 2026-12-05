package execution_test

import (
	"context"
	"errors"
	"math/big"
	"testing"

	"accesslayer/internal/attempt"
	"accesslayer/internal/core"
	"accesslayer/internal/execution"
	"accesslayer/internal/walletbridge"
)

type gasSpeedBridge struct{ request *walletbridge.SignTxRequest }

func (b *gasSpeedBridge) StartSignTx(ctx context.Context, _ string, req walletbridge.SignTxRequest) (walletbridge.Operation, error) {
	b.request = &req
	op := walletbridge.Operation{OperationID: "gas-speed-operation", Kind: walletbridge.KindSignTx}
	return op, req.BeforeOpen(ctx, op)
}

func (b *gasSpeedBridge) StartSendBatch(context.Context, string, walletbridge.SendBatchRequest) (walletbridge.Operation, error) {
	return walletbridge.Operation{}, errors.New("unexpected batch")
}

func TestGasSpeedReachesWalletWithoutIncreasingReviewedCap(t *testing.T) {
	for _, tc := range []struct {
		speed execution.GasSpeed
		tip   string
	}{
		{"low", "500000000"}, {"mid", "1000000000"}, {"high", "2000000000"}, {"", ""},
	} {
		t.Run(string(tc.speed), func(t *testing.T) {
			l := newLifecycle(t)
			review := l.confirm(t, core.Units{}, lifeMember(t, "payment", lifePayee, 5))
			if _, err := l.begin(t, review.ID); err != nil {
				t.Fatal(err)
			}
			bridge := &gasSpeedBridge{}
			if _, err := l.coord.OpenWalletWithGasSpeed(t.Context(), bridge, "browser", review.ID, l.clock, tc.speed); err != nil {
				t.Fatal(err)
			}
			got := bridge.request
			if got == nil || got.To != lifePayee.Checksum() || got.ValueWei.String() != "5" {
				t.Fatalf("payload changed: %+v", got)
			}
			if tc.speed == "" {
				if got.MaxFeePerGas != nil || got.MaxPriorityFeePerGas != nil {
					t.Fatal("legacy wallet default changed")
				}
				return
			}
			if got.MaxFeePerGas.String() != review.Quote.MaxFee.String() || got.MaxPriorityFeePerGas.String() != tc.tip {
				t.Fatalf("fees %+v", got)
			}
			saved, err := l.store.GetExecution(t.Context(), review.ID)
			if err != nil {
				t.Fatal(err)
			}
			id, bindErr := l.store.ExecutionForOperation(t.Context(), "gas-speed-operation")
			if saved.Review.RiskHash() != review.RiskHash() || bindErr != nil || id != review.ID {
				t.Fatal("review or operation binding changed")
			}
		})
	}
}

func TestGasSpeedRejectsUnknownPresetAndBatch(t *testing.T) {
	l := newLifecycle(t)
	bridge := &gasSpeedBridge{}
	if _, err := l.coord.OpenWalletWithGasSpeed(t.Context(), bridge, "browser", "missing", l.clock, "urgent"); !errors.Is(err, execution.ErrGasSpeed) {
		t.Fatalf("invalid speed: %v", err)
	}
	review := l.confirm(t, core.Units{}, lifeMember(t, "payment-a", lifePayee, 5), lifeMember(t, "payment-b", lifeOther, 6))
	if _, err := l.begin(t, review.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := l.coord.OpenWalletWithGasSpeed(t.Context(), bridge, "browser", review.ID, l.clock, "high"); !errors.Is(err, execution.ErrGasSpeedBatch) {
		t.Fatalf("batch: %v", err)
	}
	if bridge.request != nil {
		t.Fatal("opened wallet with unsupported fees")
	}
}

// Each speed's fee is the gas limit times the base fee plus its tip, capped at the reviewed maximum.
func TestGasSpeedFeeAtTheBaseFee(t *testing.T) {
	gwei := func(n int64) core.Units { u, _ := core.UnitsFromBigInt(big.NewInt(n * 1e8)); return u } // tenths of a gwei
	q := attempt.FeeQuote{GasLimit: 21000, MaxFee: gwei(300), PriorityFee: gwei(10)}
	for _, tc := range []struct {
		base  int64
		speed execution.GasSpeed
		want  string
	}{
		{100, "low", "220500000000000"}, {100, "mid", "231000000000000"}, {100, "high", "252000000000000"},
		{290, "high", "630000000000000"}, // 29 + 2 gwei is over the 30 gwei maximum
	} {
		if got := execution.GasSpeedFee(q, big.NewInt(tc.base*1e8), tc.speed).String(); got != tc.want {
			t.Errorf("base %d tenths of a gwei, %s: %s, want %s", tc.base, tc.speed, got, tc.want)
		}
	}
}
