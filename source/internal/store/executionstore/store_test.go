package executionstore

import (
	"context"

	"accesslayer/internal/store"
)

func openTestStore(ctx context.Context, dir string) (*Store, error) {
	st, err := store.Open(ctx, dir)
	if err != nil {
		return nil, err
	}
	return New(st), nil
}
