package app

import (
	"context"
	"errors"

	"accesslayer/internal/chain/rpc"
	"accesslayer/internal/egress"
)

// simulationFailure is the error of a failed pre-signing simulation. Both cases fail closed
// with code simulation_unavailable and send nothing. A retryable RPC failure (busy, rate
// limited, timed out, unreachable) says so, so the user tries again instead of doubting a
// transaction that was never checked; any other failure keeps the plain "could not be
// verified" sentence.
func simulationFailure(err error, verifyMessage string) *APIError {
	if isRetryableRPCError(err) {
		return NewError("simulation_unavailable", "The RPC could not run the simulation just now (busy, rate limited, or timed out), so nothing was sent. Try again in a moment.")
	}
	return NewError("simulation_unavailable", verifyMessage)
}

func isRetryableRPCError(err error) bool {
	return err != nil && (errors.Is(err, rpc.ErrRateLimited) || errors.Is(err, rpc.ErrHTTPStatus) ||
		errors.Is(err, egress.ErrTimeout) || errors.Is(err, egress.ErrDialFailed) || errors.Is(err, egress.ErrTLSFailed) ||
		errors.Is(err, context.DeadlineExceeded))
}
