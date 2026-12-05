package executionstore

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"accesslayer/internal/store"
)

func TestCopyStateSingleRow(t *testing.T) {
	ctx := context.Background()
	st := openConfigStore(t)
	if _, err := st.LoadCopyState(ctx); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("load before any save = %v, want ErrNotFound", err)
	}
	if err := st.SaveCopyState(ctx, 100, []byte("first"), 1); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveCopyState(ctx, 200, []byte("second"), 2); err != nil {
		t.Fatal(err)
	}
	got, err := st.LoadCopyState(ctx)
	if err != nil || got.ForkBlock != 200 || !bytes.Equal(got.State, []byte("second")) || got.SavedAtMs != 2 {
		t.Fatalf("copy state = %+v %v, want the second save", got, err)
	}
	var rows int
	if err := st.db.QueryRowContext(ctx, `SELECT count(*) FROM localnet_copy_state`).Scan(&rows); err != nil || rows != 1 {
		t.Fatalf("rows = %d %v, want 1", rows, err)
	}
	for name, save := range map[string]func() error{
		"zero block": func() error { return st.SaveCopyState(ctx, 0, []byte("x"), 3) },
		"huge block": func() error { return st.SaveCopyState(ctx, 1<<63, []byte("x"), 3) },
		"no state":   func() error { return st.SaveCopyState(ctx, 1, nil, 3) },
	} {
		if err := save(); !errors.Is(err, ErrInvalidCopyState) {
			t.Errorf("%s: SaveCopyState = %v, want ErrInvalidCopyState", name, err)
		}
	}
	if err := st.DeleteCopyState(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := st.LoadCopyState(ctx); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("load after delete = %v, want ErrNotFound", err)
	}
	if err := st.DeleteCopyState(ctx); err != nil {
		t.Fatalf("second delete: %v", err)
	}
}
