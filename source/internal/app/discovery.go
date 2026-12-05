package app

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"accesslayer/internal/egress"
	"accesslayer/internal/model/openai"
)

// Discovery finds servers the user already runs on this Mac (design 5.6 and 9.1). The page asks for
// it while Setup or Settings is open. It opens a TCP connection to a few loopback ports and asks a
// model server for its model list, and nothing else. It never changes a setting: the user switches
// to a found server with a click.

type localCandidate struct {
	PresetID string
	Port     int
	// Named is false for a port that many programs use, so a server there is "a model server" and
	// not the preset's product name.
	Named bool
}

var defaultModelCandidates = []localCandidate{{"llama-server", 8080, false}, {"ollama", 11434, true}, {"lmstudio", 1234, true}}

var defaultOwnServiceCandidates = map[ServiceName][]int{ServiceTor: {9050, 9150}, ServiceSim: {8545}}

// discoveryProbeTimeout bounds the model list request of one found server, so a port that accepts
// connections but never answers does not hold the page.
const discoveryProbeTimeout = 3 * time.Second

// DiscoverRequest has no fields.
type DiscoverRequest struct{}

// FoundModelServer is a model server that answered on this Mac. PresetID is the preset the editor
// selects for it; Name is what the page shows.
type FoundModelServer struct {
	PresetID string   `json:"presetId"`
	Name     string   `json:"name"`
	BaseURL  string   `json:"baseUrl"`
	Models   []string `json:"models"`
}

type DiscoverLocalModelsResponse struct {
	Servers []FoundModelServer `json:"servers"`
}

// FoundService is a program that listens on the usual port of a service the user may run. Addr is
// in the form SetServiceMode takes for mode own.
type FoundService struct {
	Service ServiceName `json:"service"`
	Addr    string      `json:"addr"`
}

type DiscoverOwnServicesResponse struct {
	Services []FoundService `json:"services"`
}

// DiscoverLocalModels looks for model servers on the preset ports.
func (a *API) DiscoverLocalModels(ctx context.Context, _ DiscoverRequest) (DiscoverLocalModelsResponse, error) {
	return a.discoverLocalModels(ctx, defaultModelCandidates), nil
}

func (a *API) discoverLocalModels(ctx context.Context, cands []localCandidate) DiscoverLocalModelsResponse {
	out := DiscoverLocalModelsResponse{Servers: []FoundModelServer{}}
	for _, c := range cands {
		addr := "127.0.0.1:" + strconv.Itoa(c.Port)
		if egress.ProbeLoopbackTCP(ctx, addr) != nil {
			continue
		}
		baseURL := "http://" + addr + "/v1"
		models, ok := a.listLocalModels(ctx, c.PresetID, baseURL)
		if !ok {
			continue
		}
		name := "a model server"
		if p, found := openai.PresetByID(c.PresetID); found && c.Named {
			name = p.DisplayName
		}
		out.Servers = append(out.Servers, FoundModelServer{PresetID: c.PresetID, Name: name, BaseURL: baseURL, Models: models})
	}
	return out
}

// listLocalModels asks a loopback server for its model list through a handle that can send only
// the preset's GET routes and no credential.
func (a *API) listLocalModels(ctx context.Context, presetID, baseURL string) ([]string, bool) {
	var getOnly []egress.Route
	for _, r := range openai.ResolveRoutes(presetID, baseURL).AllowedRoutes() {
		if r.Method == http.MethodGet {
			getOnly = append(getOnly, r)
		}
	}
	ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL:          baseURL,
		DestinationLabel: baseURL,
		AllowedRoutes:    getOnly,
		Journal:          a.journal,
	})
	if err != nil {
		return nil, false
	}
	defer ep.Close()
	probeCtx, cancel := context.WithTimeout(ctx, discoveryProbeTimeout)
	defer cancel()
	res, err := a.modelAdapter.Probe(probeCtx, ep, presetID, baseURL, a.buildModelRedactor(nil, baseURL, false))
	if err != nil || !res.OK {
		return nil, false
	}
	models := res.DiscoveredModels
	if models == nil {
		models = []string{}
	}
	return models, true
}

// DiscoverOwnServices looks for programs on the usual ports of Tor and Anvil.
func (a *API) DiscoverOwnServices(ctx context.Context, _ DiscoverRequest) (DiscoverOwnServicesResponse, error) {
	return discoverOwnServices(ctx, defaultOwnServiceCandidates), nil
}

func discoverOwnServices(ctx context.Context, cands map[ServiceName][]int) DiscoverOwnServicesResponse {
	out := DiscoverOwnServicesResponse{Services: []FoundService{}}
	for _, s := range AllServices {
		for _, port := range cands[s] {
			addr := "127.0.0.1:" + strconv.Itoa(port)
			if egress.ProbeLoopbackTCP(ctx, addr) != nil {
				continue
			}
			if s == ServiceSim {
				addr = "http://" + addr
			}
			out.Services = append(out.Services, FoundService{Service: s, Addr: addr})
		}
	}
	return out
}
