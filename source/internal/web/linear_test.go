package web

import (
	"runtime"
	"time"
)

const linearRuns = 5

func costs(prepare ...func() func()) []time.Duration {
	best := make([]time.Duration, len(prepare))
	for i := range best {
		best[i] = time.Duration(1<<63 - 1)
	}
	for range linearRuns {
		for i, p := range prepare {
			work := p()
			runtime.GC()
			start := cpuTime()
			work()
			best[i] = min(best[i], cpuTime()-start)
		}
	}
	return best
}
