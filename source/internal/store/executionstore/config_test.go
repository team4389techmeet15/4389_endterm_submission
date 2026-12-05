package executionstore

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/store"
)

func openConfigStore(t *testing.T) *Store {
	t.Helper()
	st, err := openTestStore(context.Background(), t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestFreshExecutionConfigHasServiceDefaults(t *testing.T) {
	st := openConfigStore(t)
	got, err := st.GetExecutionConfig(context.Background())
	want := ExecutionConfig{SimMode: store.ModeIncluded, HeliosMode: store.ModeOff, LocalnetMode: LocalnetPlain}
	if err != nil || got != want {
		t.Fatalf("fresh config = %+v %v, want %+v", got, err, want)
	}
}

func TestExecutionConfigRefusesBadConsensusID(t *testing.T) {
	ctx := context.Background()
	st := openConfigStore(t)
	base, err := st.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if base.HeliosConsensus != "" {
		t.Fatalf("a fresh config names consensus server %q", base.HeliosConsensus)
	}
	for _, id := range []string{"Bad ID!", "UPPER", "a_b", "a.b", "a\n", " a", strings.Repeat("a", 33)} {
		cfg := base
		cfg.HeliosConsensus = id
		if err := st.SetExecutionConfig(ctx, cfg); !errors.Is(err, ErrExecutionConfig) {
			t.Fatalf("SetExecutionConfig(consensus %q) = %v, want ErrExecutionConfig", id, err)
		}
	}
	for _, id := range []string{"sepolia-1", strings.Repeat("a", 32), ""} {
		cfg := base
		cfg.HeliosConsensus = id
		if err := st.SetExecutionConfig(ctx, cfg); err != nil {
			t.Fatalf("SetExecutionConfig(consensus %q): %v", id, err)
		}
		if got, err := st.GetExecutionConfig(ctx); err != nil || got.HeliosConsensus != id {
			t.Fatalf("consensus after saving %q = %q %v", id, got.HeliosConsensus, err)
		}
	}
	cfg := base
	cfg.HeliosMode = store.ModeIncluded
	if err := st.SetExecutionConfig(ctx, cfg); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetExecutionConfig(ctx); err != nil || got.HeliosConsensus != "" {
		t.Fatalf("included Helios read consensus %q %v, want no server filled in", got.HeliosConsensus, err)
	}
}

func TestLocalnetPortBounds(t *testing.T) {
	ctx := context.Background()
	st := openConfigStore(t)
	base, err := st.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, port := range []int{80, 1023, 65536, -1} {
		cfg := base
		cfg.LocalnetPort = port
		if err := st.SetExecutionConfig(ctx, cfg); !errors.Is(err, ErrExecutionConfig) {
			t.Fatalf("SetExecutionConfig(localnet port %d) = %v, want ErrExecutionConfig", port, err)
		}
	}
	for _, port := range []int{1024, 65535, 0} {
		cfg := base
		cfg.LocalnetPort = port
		if err := st.SetExecutionConfig(ctx, cfg); err != nil {
			t.Fatalf("SetExecutionConfig(localnet port %d): %v", port, err)
		}
		if got, err := st.GetExecutionConfig(ctx); err != nil || got.LocalnetPort != port {
			t.Fatalf("localnet port after saving %d = %d %v", port, got.LocalnetPort, err)
		}
	}
}

func TestExecutionConfigModes(t *testing.T) {
	ctx := context.Background()
	st := openConfigStore(t)
	base, err := st.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []ExecutionConfig{
		{SimMode: "", HeliosMode: store.ModeOff},
		{SimMode: "on", HeliosMode: store.ModeOff},
		{SimMode: store.ModeIncluded, HeliosMode: ""},
		{SimMode: store.ModeIncluded, HeliosMode: "Own"},
	} {
		if err := st.SetExecutionConfig(ctx, bad); !errors.Is(err, ErrExecutionConfig) {
			t.Fatalf("SetExecutionConfig(%+v) = %v, want ErrExecutionConfig", bad, err)
		}
	}
	if got, err := st.GetExecutionConfig(ctx); err != nil || got != base {
		t.Fatalf("a refused save changed the config: %+v %v", got, err)
	}
	want := ExecutionConfig{
		SimAnvilURL: "http://127.0.0.1:8546", SimMode: store.ModeOwn,
		HeliosMode: store.ModeIncluded, HeliosConsensus: "sepolia-1", LocalnetPort: 18545,
		LocalnetMode: LocalnetPlain,
	}
	if err := st.SetExecutionConfig(ctx, want); err != nil {
		t.Fatal(err)
	}
	if got, err := st.GetExecutionConfig(ctx); err != nil || got != want {
		t.Fatalf("config = %+v %v, want %+v", got, err, want)
	}
}

func TestExecutionConfigMainnetCopyFields(t *testing.T) {
	ctx := context.Background()
	st := openConfigStore(t)
	base, err := st.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	const ref = "0123456789abcdef0123456789abcdef"
	for name, change := range map[string]func(*ExecutionConfig){
		"no mode":      func(c *ExecutionConfig) { c.LocalnetMode = "" },
		"unknown mode": func(c *ExecutionConfig) { c.LocalnetMode = "fork" },
		"copy without ref": func(c *ExecutionConfig) {
			c.LocalnetMode, c.LocalnetForkOrigin = LocalnetMainnetCopy, "https://rpc.example.com"
		},
		"copy without host": func(c *ExecutionConfig) { c.LocalnetMode, c.LocalnetForkSecretRef = LocalnetMainnetCopy, ref },
		"ref alone":         func(c *ExecutionConfig) { c.LocalnetForkSecretRef = ref },
		"origin alone":      func(c *ExecutionConfig) { c.LocalnetForkOrigin = "https://rpc.example.com" },
		"upper ref": func(c *ExecutionConfig) {
			c.LocalnetForkSecretRef, c.LocalnetForkOrigin = strings.ToUpper(ref), "https://rpc.example.com"
		},
		"short ref": func(c *ExecutionConfig) {
			c.LocalnetForkSecretRef, c.LocalnetForkOrigin = ref[:31], "https://rpc.example.com"
		},
		"http origin": func(c *ExecutionConfig) {
			c.LocalnetForkSecretRef, c.LocalnetForkOrigin = ref, "http://rpc.example.com"
		},
		"origin with path": func(c *ExecutionConfig) {
			c.LocalnetForkSecretRef, c.LocalnetForkOrigin = ref, "https://rpc.example.com/key"
		},
		"origin with user": func(c *ExecutionConfig) {
			c.LocalnetForkSecretRef, c.LocalnetForkOrigin = ref, "https://k@rpc.example.com"
		},
		"origin with query": func(c *ExecutionConfig) {
			c.LocalnetForkSecretRef, c.LocalnetForkOrigin = ref, "https://rpc.example.com?k=1"
		},
		"origin upper host": func(c *ExecutionConfig) {
			c.LocalnetForkSecretRef, c.LocalnetForkOrigin = ref, "https://RPC.example.com"
		},
	} {
		cfg := base
		change(&cfg)
		if err := st.SetExecutionConfig(ctx, cfg); !errors.Is(err, ErrExecutionConfig) {
			t.Errorf("%s: SetExecutionConfig = %v, want ErrExecutionConfig", name, err)
		}
	}
	if got, err := st.GetExecutionConfig(ctx); err != nil || got != base {
		t.Fatalf("a refused save changed the config: %+v %v", got, err)
	}
	for _, want := range []ExecutionConfig{
		{LocalnetMode: LocalnetMainnetCopy, LocalnetForkSecretRef: ref, LocalnetForkOrigin: "https://rpc.example.com"},
		{LocalnetMode: LocalnetPlain, LocalnetForkSecretRef: ref, LocalnetForkOrigin: "https://rpc.example.com:8443"},
		{LocalnetMode: LocalnetPlain},
	} {
		want.SimMode, want.HeliosMode = base.SimMode, base.HeliosMode
		if err := st.SetExecutionConfig(ctx, want); err != nil {
			t.Fatalf("SetExecutionConfig(%+v): %v", want, err)
		}
		if got, err := st.GetExecutionConfig(ctx); err != nil || got != want {
			t.Fatalf("config = %+v %v, want %+v", got, err, want)
		}
	}
}

func TestExecutionConfigJSONHidesForkSecretRef(t *testing.T) {
	data, err := json.Marshal(ExecutionConfig{LocalnetMode: LocalnetMainnetCopy, LocalnetForkSecretRef: "0123456789abcdef0123456789abcdef", LocalnetForkOrigin: "https://rpc.example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "0123456789abcdef") || !strings.Contains(string(data), `"localnetMode":"mainnet_copy"`) ||
		!strings.Contains(string(data), `"localnetForkOrigin":"https://rpc.example.com"`) {
		t.Fatalf("config JSON = %s", data)
	}
}
