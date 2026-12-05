package app

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/egress"
)

func TestSimulationFailureTellsRetryableRPCErrorsApart(t *testing.T) {
	const verify = "The canonical deposit could not be verified in simulation."
	for _, err := range []error{fmt.Errorf("simulate: %w", rpc.ErrRateLimited), egress.ErrTimeout, egress.ErrDialFailed, context.DeadlineExceeded} {
		got := simulationFailure(err, verify)
		if got.Code != "simulation_unavailable" || !strings.Contains(got.Message, "Try again in a moment") || !strings.Contains(got.Message, "nothing was sent") {
			t.Errorf("%v -> %+v", err, got)
		}
	}
	for _, err := range []error{errors.New("simulated effects differ"), nil, rpc.ErrRemote} {
		if got := simulationFailure(err, verify); got.Code != "simulation_unavailable" || got.Message != verify {
			t.Errorf("%v -> %+v", err, got)
		}
	}
}
