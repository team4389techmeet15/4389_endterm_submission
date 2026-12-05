//go:build darwin

package main

import (
	"context"
	"fmt"
	"net"
	"strconv"
)

// dialLoopback connects to 127.0.0.1:port. It is the only dial in this
// package (internal/archtest rule helperhost-loopback-dial).
func dialLoopback(ctx context.Context, port int) (net.Conn, error) {
	if port < 1 || port > 65535 {
		return nil, fmt.Errorf("port %d is outside 1 to 65535", port)
	}
	return (&net.Dialer{}).DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
}
