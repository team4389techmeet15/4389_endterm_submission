package guard

import (
	"context"
	"testing"
)

func TestZkAddressIsNotASecret(t *testing.T) {
	g := New(Config{})
	const zk = "0zk1qyk9nn28x0u3rwn5pknglda68wrn7gw6anjw8gg94mcj6eq5u48t7unpd9kx0h6c5ama02nutwtcqc979wnce0qwly4y7w4rls5cq040g7z8eagshxrw5m5vcdk"
	dec, err := g.CheckUserInput(context.Background(), "send 5 USDC to "+zk)
	if err != nil || dec.Blocked {
		t.Fatalf("0zk address blocked: %+v, %v", dec, err)
	}
}
