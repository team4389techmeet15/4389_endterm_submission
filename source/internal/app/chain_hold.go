package app

import (
	"regexp"
	"runtime"
	"strings"
	"time"
)

// slowChainHold is how long one holder may keep the chain gate before the log names it.
const slowChainHold = 3 * time.Second

// closureSuffix is the ".func1" part that Go adds to the name of a closure.
var closureSuffix = regexp.MustCompile(`(\.func\d+)+$`)

// gateRelease returns the release of the chain gate that holder took now. A long hold is
// logged with the holder's name, so a user action that waited can be traced to what held it.
func (a *API) gateRelease(holder string) func() {
	start := time.Now()
	return func() {
		<-a.chainGate
		if d := time.Since(start); d > slowChainHold {
			logf("chain", "%s held the chain for %s", holder, d.Round(time.Millisecond))
		}
	}
}

// chainHolder names the first caller outside the helpers that open the chain.
func chainHolder() string {
	pcs := make([]uintptr, 12)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for {
		f, more := frames.Next()
		name := closureSuffix.ReplaceAllString(f.Function, "")
		name = name[strings.LastIndex(name, ".")+1:]
		if name != "chainHolder" && !strings.HasPrefix(name, "openChain") && name != "activeRPCEndpoint" {
			return name
		}
		if !more {
			return "unknown"
		}
	}
}
