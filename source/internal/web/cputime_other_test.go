//go:build !unix

package web

import "time"

func cpuTime() time.Duration { return time.Duration(time.Now().UnixNano()) }
