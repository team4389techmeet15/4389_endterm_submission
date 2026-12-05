package app

import (
	"context"
	"runtime/debug"
	"sync"
	"time"
)

// buildRevision is the VCS revision the binary was built from, or empty.
var buildRevision = sync.OnceValue(func() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" {
			return s.Value
		}
	}
	return ""
})

// readProbeCountEnd reads the conversation's probe counter at the end of a turn.
func (a *API) readProbeCountEnd(turnCtx context.Context, convID string) (int, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(turnCtx), 5*time.Second)
	defer cancel()
	return a.store.ProbeCount(ctx, convID)
}

// recordProbeCountEnd stores probes on the turn's diagnostics row. It is best effort: a
// failure changes nothing else of the turn.
func (a *API) recordProbeCountEnd(turnCtx context.Context, turnID string, probes int) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(turnCtx), 5*time.Second)
	defer cancel()
	_ = a.store.SetProbeCountEnd(ctx, turnID, probes)
}
