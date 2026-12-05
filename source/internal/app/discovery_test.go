package app

import (
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"sync"
	"testing"

	"accesslayer/internal/store"
)

// Every server in these tests listens on 127.0.0.1:0. The default ports, 8080 among them, are
// only compared as data.

type modelListServer struct {
	*httptest.Server
	mu    sync.Mutex
	paths []string
}

func newModelListServer(t *testing.T, models string) *modelListServer {
	t.Helper()
	s := &modelListServer{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.paths = append(s.paths, r.Method+" "+r.URL.Path)
		s.mu.Unlock()
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(models))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *modelListServer) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.paths...)
}

func listenerPort(t *testing.T, addr net.Addr) int {
	t.Helper()
	return addr.(*net.TCPAddr).Port
}

// closedPort returns a loopback port that nothing listens on.
func closedPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := listenerPort(t, ln.Addr())
	_ = ln.Close()
	return port
}

func TestDefaultCandidatePorts(t *testing.T) {
	wantModels := []localCandidate{{"llama-server", 8080, false}, {"ollama", 11434, true}, {"lmstudio", 1234, true}}
	if !reflect.DeepEqual(defaultModelCandidates, wantModels) {
		t.Fatalf("model candidates = %+v, want %+v", defaultModelCandidates, wantModels)
	}
	wantOwn := map[ServiceName][]int{ServiceTor: {9050, 9150}, ServiceSim: {8545}}
	if !reflect.DeepEqual(defaultOwnServiceCandidates, wantOwn) {
		t.Fatalf("own service candidates = %+v, want %+v", defaultOwnServiceCandidates, wantOwn)
	}
}

func TestDiscoverLocalModelsNamesOnlyNamedPresets(t *testing.T) {
	h := newTestHarness(t)
	generic := newModelListServer(t, `{"data":[{"id":"qwen-small"}]}`)
	ollama := newModelListServer(t, `{"data":[{"id":"llama3:8b"},{"id":"qwen2.5:7b"}]}`)
	genericPort := listenerPort(t, generic.Listener.Addr())
	ollamaPort := listenerPort(t, ollama.Listener.Addr())

	got := h.api.discoverLocalModels(t.Context(), []localCandidate{
		{"llama-server", genericPort, false},
		{"ollama", ollamaPort, true},
		{"lmstudio", closedPort(t), true},
	})
	want := []FoundModelServer{
		{PresetID: "llama-server", Name: "a model server", BaseURL: "http://127.0.0.1:" + strconv.Itoa(genericPort) + "/v1", Models: []string{"qwen-small"}},
		{PresetID: "ollama", Name: "Ollama", BaseURL: "http://127.0.0.1:" + strconv.Itoa(ollamaPort) + "/v1", Models: []string{"llama3:8b", "qwen2.5:7b"}},
	}
	if !reflect.DeepEqual(got.Servers, want) {
		t.Fatalf("servers = %+v, want %+v", got.Servers, want)
	}
	// Discovery asks for the model list and nothing else.
	for _, s := range []*modelListServer{generic, ollama} {
		if paths := s.seen(); !reflect.DeepEqual(paths, []string{"GET /v1/models"}) {
			t.Fatalf("a found server saw %v, want only GET /v1/models", paths)
		}
	}
}

func TestDiscoverLocalModelsSkipsANonModelListener(t *testing.T) {
	h := newTestHarness(t)
	// Something answers on the port, but it is not a model server.
	other := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(other.Close)
	got := h.api.discoverLocalModels(t.Context(), []localCandidate{{"ollama", listenerPort(t, other.Listener.Addr()), true}})
	if len(got.Servers) != 0 {
		t.Fatalf("servers = %+v, want none", got.Servers)
	}
}

func TestDiscoverOwnServicesReportsListeners(t *testing.T) {
	tor, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tor.Close() })
	sim, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sim.Close() })
	torPort, simPort := listenerPort(t, tor.Addr()), listenerPort(t, sim.Addr())

	got := discoverOwnServices(t.Context(), map[ServiceName][]int{
		ServiceTor: {closedPort(t), torPort},
		ServiceSim: {simPort},
	})
	want := []FoundService{
		{Service: ServiceTor, Addr: "127.0.0.1:" + strconv.Itoa(torPort)},
		{Service: ServiceSim, Addr: "http://127.0.0.1:" + strconv.Itoa(simPort)},
	}
	if !reflect.DeepEqual(got.Services, want) {
		t.Fatalf("services = %+v, want %+v", got.Services, want)
	}
}

func TestDiscoveryNeverChangesSettings(t *testing.T) {
	ctx := t.Context()
	h := newTestHarness(t)
	withFakeHelperHost(t, h)
	setTorMode(t, h, store.ModeIncluded, "")
	server := newModelListServer(t, `{"data":[{"id":"m"}]}`)
	torLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = torLn.Close() })

	beforeSettings, err := h.store.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	beforeExec, err := h.api.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	beforeModels, err := h.store.ListModelConnections(ctx)
	if err != nil {
		t.Fatal(err)
	}
	dialogs := confirmCount(h.prompter)

	if got := h.api.discoverLocalModels(ctx, []localCandidate{{"ollama", listenerPort(t, server.Listener.Addr()), true}}); len(got.Servers) != 1 {
		t.Fatalf("servers = %+v, want one", got.Servers)
	}
	if got := discoverOwnServices(ctx, map[ServiceName][]int{ServiceTor: {listenerPort(t, torLn.Addr())}}); len(got.Services) != 1 {
		t.Fatalf("services = %+v, want one", got.Services)
	}

	afterSettings, err := h.store.GetSettings(ctx)
	if err != nil {
		t.Fatal(err)
	}
	afterExec, err := h.api.executionStore.GetExecutionConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	afterModels, err := h.store.ListModelConnections(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(beforeSettings, afterSettings) || beforeExec != afterExec || len(beforeModels) != len(afterModels) {
		t.Fatalf("discovery changed settings: %+v -> %+v, %+v -> %+v, %d -> %d models",
			beforeSettings, afterSettings, beforeExec, afterExec, len(beforeModels), len(afterModels))
	}
	if afterSettings.TorMode != store.ModeIncluded {
		t.Fatalf("Tor = %q, want included", afterSettings.TorMode)
	}
	if n := confirmCount(h.prompter) - dialogs; n != 0 {
		t.Fatalf("discovery opened %d dialogs", n)
	}
}
