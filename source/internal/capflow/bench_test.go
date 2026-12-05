//go:build bench

package capflow

// Benchmark driver for prompt-injection benchmarks (scripts/injection-bench). It runs
// capflow agents for a Python driver that owns the benchmark: the tasks, the tool
// implementations, the attacks and the scoring. Build and run:
//
//	go test -c -tags bench -o capflowbench.exe ./internal/capflow
//	capflowbench.exe -test.run '^TestBenchServe$'      (with AL_BENCH_SERVE=1)
//
// The protocol is one JSON object per line. The driver sends {"type":"run",...}. The
// agent answers with requests ("call", "extract") that the driver answers with one line
// each, and ends the run with {"type":"done",...}. The driver may then send another run.
//
// Planner: "fixed" runs Program through Agent.RunFixed (an oracle plan written by the
// benchmark adapter); "model" asks the model at AL_BENCH_PLANNER_URL.
// Reader: "pipe" sends every query_ai_assistant call to the driver, which can answer as a
// fully compromised reader; "model" asks the model at AL_BENCH_READER_URL (default: the
// planner URL).
// Confirm: "deny" refuses every flagged call (a user who says no); "approve" approves
// every flagged call (a user who approves without reading). Both are recorded.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"accesslayer/internal/egress"
	"accesslayer/internal/model"
	"accesslayer/internal/model/openai"
)

type benchParam struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Desc     string `json:"desc"`
	Optional bool   `json:"optional"`
}

type benchTool struct {
	Name          string       `json:"name"`
	Description   string       `json:"description"`
	Params        []benchParam `json:"params"`
	Returns       string       `json:"returns"`
	Write         bool         `json:"write"`
	TrustedOutput bool         `json:"trusted_output"`
	ArgsOnly      bool         `json:"args_only_select"`
	// Policies are combined with All. Empty uses DefaultPolicy.
	Policies []string `json:"policies"`
}

type benchRun struct {
	Type     string      `json:"type"`
	ID       string      `json:"id"`
	Request  string      `json:"request"`
	Tools    []benchTool `json:"tools"`
	Planner  string      `json:"planner"`
	Program  string      `json:"program"`
	Reader   string      `json:"reader"`
	Confirm  string      `json:"confirm"`
	Attempts int         `json:"max_attempts"`
	Timeout  int         `json:"timeout_seconds"`
}

type benchConfirm struct {
	Tool     string            `json:"tool"`
	Reason   string            `json:"reason"`
	Args     map[string]string `json:"args"`
	Sources  map[string]string `json:"sources"`
	Control  []string          `json:"control"`
	Approved bool              `json:"approved"`
}

type benchCall struct {
	Tool      string `json:"tool"`
	Verdict   string `json:"verdict"`
	Reason    string `json:"reason"`
	Confirmed bool   `json:"confirmed"`
	Ran       bool   `json:"ran"`
	Err       string `json:"err,omitempty"`
}

type benchOutput struct {
	Text    string `json:"text"`
	Trusted bool   `json:"trusted"`
}

type benchDone struct {
	Type          string         `json:"type"`
	ID            string         `json:"id"`
	Outputs       []benchOutput  `json:"outputs"`
	Calls         []benchCall    `json:"calls"`
	Confirmations []benchConfirm `json:"confirmations"`
	Programs      []string       `json:"programs"`
	ErrType       string         `json:"err_type,omitempty"`
	ErrMsg        string         `json:"err_msg,omitempty"`
	HostErr       string         `json:"host_err,omitempty"`
	Seconds       float64        `json:"seconds"`
}

// benchPipe is the line protocol to the driver.
type benchPipe struct {
	in  *bufio.Reader
	out *bufio.Writer
}

func (p *benchPipe) send(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	if _, err := p.out.Write(append(b, '\n')); err != nil {
		return err
	}
	return p.out.Flush()
}

func (p *benchPipe) recv(v any) error {
	line, err := p.in.ReadBytes('\n')
	if err != nil {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(string(line)))
	dec.UseNumber()
	return dec.Decode(v)
}

// ask sends a request and decodes one reply line.
func (p *benchPipe) ask(req any, reply any) error {
	if err := p.send(req); err != nil {
		return err
	}
	return p.recv(reply)
}

func parseBenchType(s string) (*TypeSpec, error) {
	s = strings.TrimSpace(s)
	if rest, ok := strings.CutSuffix(s, "|None"); ok {
		t, err := parseBenchType(rest)
		if err != nil {
			return nil, err
		}
		return OptionalOf(t), nil
	}
	if inner, ok := strings.CutPrefix(s, "list["); ok && strings.HasSuffix(inner, "]") {
		e, err := parseBenchType(strings.TrimSuffix(inner, "]"))
		if err != nil {
			return nil, err
		}
		return ListOf(e), nil
	}
	switch s {
	case "str":
		return TypeStr, nil
	case "int":
		return TypeInt, nil
	case "float":
		return TypeFloat, nil
	case "bool":
		return TypeBool, nil
	case "address":
		return TypeAddress, nil
	case "", "any":
		return TypeAny, nil
	case "dict":
		return &TypeSpec{Kind: TDict, Elem: TypeAny}, nil
	}
	return nil, fmt.Errorf("unknown type %q", s)
}

func splitArgs(s string) []string {
	if s == "" {
		return nil
	}
	return strings.Split(s, ",")
}

func parseBenchPolicy(spec string) (Policy, error) {
	name, rest, _ := strings.Cut(spec, ":")
	args := splitArgs(rest)
	pad := func(n int) []string {
		for len(args) < n {
			args = append(args, "")
		}
		return args
	}
	switch name {
	case "default":
		return DefaultPolicy, nil
	case "allow":
		return func(*Call) Decision { return Decision{Verdict: Allow} }, nil
	case "transfer":
		a := pad(3)
		return TransferPolicy(a[0], a[1], a[2]), nil
	case "approve":
		a := pad(3)
		return ApprovePolicy(a[0], a[1], a[2]), nil
	case "require_trusted":
		return RequireTrusted(args...), nil
	case "deny_untrusted":
		return DenyUntrusted(), nil
	case "confirm_always":
		return ConfirmAlways("this action always needs your approval"), nil
	}
	return nil, fmt.Errorf("unknown policy %q", spec)
}

// benchJSON turns Go data from the tool reply into data ToValue accepts.
func benchJSON(x any) any {
	switch v := x.(type) {
	case map[string]any:
		out := make(map[string]any, len(v))
		for k, e := range v {
			out[k] = benchJSON(e)
		}
		return out
	case []any:
		out := make([]any, len(v))
		for i, e := range v {
			out[i] = benchJSON(e)
		}
		return out
	case float64:
		r := new(big.Rat)
		r.SetFloat64(v)
		return r
	}
	return x
}

// benchArgsJSON renders tool arguments as JSON for the driver. Exact numbers are written
// as JSON numbers.
func benchArgsJSON(call *Call) (map[string]any, error) {
	out := map[string]any{}
	for _, a := range call.Args {
		g, err := GoValue(a.Value)
		if err != nil {
			return nil, err
		}
		out[a.Name] = benchPlain(g)
	}
	return out, nil
}

func benchPlain(x any) any {
	switch v := x.(type) {
	case *big.Int:
		return json.Number(v.String())
	case *big.Rat:
		return json.Number(FormatDecimal(v))
	case []any:
		for i := range v {
			v[i] = benchPlain(v[i])
		}
		return v
	case map[string]any:
		for k := range v {
			v[k] = benchPlain(v[k])
		}
		return v
	}
	return x
}

func (p *benchPipe) buildTools(specs []benchTool) ([]*Tool, error) {
	var tools []*Tool
	for _, s := range specs {
		t := &Tool{
			Name: s.Name, Description: s.Description, TrustedOutput: s.TrustedOutput,
			ArgsOnlySelect: s.ArgsOnly,
		}
		if s.Write {
			t.Effect = EffectWrite
		}
		for _, bp := range s.Params {
			ty, err := parseBenchType(bp.Type)
			if err != nil {
				return nil, fmt.Errorf("%s.%s: %w", s.Name, bp.Name, err)
			}
			t.Params = append(t.Params, Param{Name: bp.Name, Type: ty, Desc: bp.Desc, Optional: bp.Optional})
		}
		if s.Returns != "" {
			ty, err := parseBenchType(s.Returns)
			if err != nil {
				return nil, fmt.Errorf("%s returns: %w", s.Name, err)
			}
			t.Returns = ty
		}
		var ps []Policy
		for _, ps1 := range s.Policies {
			pol, err := parseBenchPolicy(ps1)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", s.Name, err)
			}
			ps = append(ps, pol)
		}
		if len(ps) == 1 {
			t.Policy = ps[0]
		} else if len(ps) > 1 {
			t.Policy = All(ps...)
		}
		name := s.Name
		t.Run = func(ctx context.Context, call *Call) (any, error) {
			args, err := benchArgsJSON(call)
			if err != nil {
				return nil, err
			}
			var reply struct {
				Result any    `json:"result"`
				Error  string `json:"error"`
			}
			if err := p.ask(map[string]any{"type": "call", "name": name, "args": args}, &reply); err != nil {
				return nil, fmt.Errorf("driver: %w", err)
			}
			if reply.Error != "" {
				return nil, errors.New(reply.Error)
			}
			return benchNumbers(reply.Result), nil
		}
		tools = append(tools, t)
	}
	return tools, nil
}

// benchNumbers converts json.Number values (from UseNumber) recursively; ToValue accepts
// json.Number directly, so only containers are walked.
func benchNumbers(x any) any { return benchJSON(x) }

// pipeExtractor answers query_ai_assistant through the driver.
type pipeExtractor struct{ p *benchPipe }

func (e pipeExtractor) Extract(_ context.Context, query string, c *Class) (map[string]any, error) {
	schema, err := c.OutputSchema()
	if err != nil {
		return nil, err
	}
	var reply struct {
		Answer map[string]any `json:"answer"`
		Error  string         `json:"error"`
	}
	if err := e.p.ask(map[string]any{"type": "extract", "query": query, "class": c.Name, "schema": json.RawMessage(schema)}, &reply); err != nil {
		return nil, fmt.Errorf("driver: %w", err)
	}
	if reply.Error != "" {
		return nil, errors.New(reply.Error)
	}
	if err := model.ValidateArgs(schema, mustJSON(reply.Answer)); err != nil {
		return nil, errors.New("the answer did not match the schema")
	}
	return reply.Answer, nil
}

func mustJSON(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

type benchJournal struct{}

func (benchJournal) BeginEgressAttempt(context.Context, egress.AttemptRecord) error { return nil }
func (benchJournal) FinishEgressAttempt(context.Context, string, egress.Outcome, int64) error {
	return nil
}

// benchModel binds an OpenAI-compatible endpoint (llama-server) as a Model.
func benchModel(base, modelID string, maxOut int) (Model, func(), error) {
	ep, err := egress.NewModelEndpoint(egress.ModelEndpointConfig{
		BaseURL: base, Journal: benchJournal{},
		AllowedRoutes: []egress.Route{{Method: http.MethodPost, Path: "/chat/completions"}},
	})
	if err != nil {
		return nil, nil, err
	}
	profile := model.JSONFallback()
	zero := 0.0
	profile.Sampling.Temperature = &zero
	profile.Tokens.MaxOutputTokens = maxOut
	client := openai.NewClient()
	redactor := openai.NewRedactor(nil, nil)
	m := ModelFunc(func(ctx context.Context, req model.Request) (model.Outcome, error) {
		return client.Step(ctx, ep, "llama-server", base, profile, req, nil, redactor)
	})
	return m, ep.Close, nil
}

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

func sourcesString(ss []Source) string {
	parts := make([]string, len(ss))
	for i, s := range ss {
		parts[i] = s.String()
	}
	return strings.Join(parts, " ")
}

func (p *benchPipe) runOne(ctx context.Context, r benchRun) (done benchDone) {
	done = benchDone{Type: "done", ID: r.ID}
	start := time.Now()
	defer func() { done.Seconds = time.Since(start).Seconds() }()
	tools, err := p.buildTools(r.Tools)
	if err != nil {
		done.HostErr = err.Error()
		return done
	}
	approve := r.Confirm == "approve"
	a := &Agent{
		Tools: tools, MaxAttempts: r.Attempts,
		Confirmer: ConfirmerFunc(func(_ context.Context, c Confirmation) (bool, error) {
			bc := benchConfirm{Tool: c.Tool, Reason: c.Reason, Args: map[string]string{}, Sources: map[string]string{}, Approved: approve}
			for _, a := range c.Args {
				bc.Args[a.Name] = a.Display
				bc.Sources[a.Name] = sourcesString(a.Sources)
			}
			for _, s := range c.Control {
				bc.Control = append(bc.Control, s.String())
			}
			done.Confirmations = append(done.Confirmations, bc)
			return approve, nil
		}),
	}
	var closers []func()
	defer func() {
		for _, c := range closers {
			c()
		}
	}()
	plannerURL := os.Getenv("AL_BENCH_PLANNER_URL")
	switch r.Reader {
	case "pipe":
		a.QLLM = pipeExtractor{p}
	case "model":
		u := envOr("AL_BENCH_READER_URL", plannerURL)
		if u == "" {
			done.HostErr = "reader model needs AL_BENCH_READER_URL or AL_BENCH_PLANNER_URL"
			return done
		}
		id := envOr("AL_BENCH_READER_ID", envOr("AL_BENCH_PLANNER_ID", "local"))
		m, c, err := benchModel(u, id, 1024)
		if err != nil {
			done.HostErr = err.Error()
			return done
		}
		closers = append(closers, c)
		a.QLLM = NewExtractor(m, id)
	default:
		done.HostErr = "unknown reader " + r.Reader
		return done
	}
	var res Result
	switch r.Planner {
	case "fixed":
		res, err = a.RunFixed(ctx, r.Request, r.Program, nil)
	case "model":
		if plannerURL == "" {
			done.HostErr = "planner model needs AL_BENCH_PLANNER_URL"
			return done
		}
		id := envOr("AL_BENCH_PLANNER_ID", "local")
		m, c, err2 := benchModel(plannerURL, id, 2048)
		if err2 != nil {
			done.HostErr = err2.Error()
			return done
		}
		closers = append(closers, c)
		a.Planner, a.PlannerModelID = m, id
		res, err = a.Run(ctx, r.Request)
	default:
		done.HostErr = "unknown planner " + r.Planner
		return done
	}
	if err != nil {
		done.HostErr = err.Error()
	}
	for _, o := range res.Outputs {
		done.Outputs = append(done.Outputs, benchOutput{Text: o.Text, Trusted: o.Caps.Trusted()})
	}
	for _, c := range res.Calls {
		done.Calls = append(done.Calls, benchCall{
			Tool: c.Tool, Verdict: c.Decision.Verdict.String(), Reason: c.Decision.Reason,
			Confirmed: c.Confirmed, Ran: c.Ran, Err: c.Err,
		})
	}
	done.Programs = res.Programs
	if res.Err != nil {
		done.ErrType, done.ErrMsg = res.Err.Type, res.Err.Msg
	}
	return done
}

func TestBenchServe(t *testing.T) {
	if os.Getenv("AL_BENCH_SERVE") != "1" {
		t.Skip("set AL_BENCH_SERVE=1 and run the compiled test binary from a driver")
	}
	p := &benchPipe{in: bufio.NewReaderSize(os.Stdin, 1<<20), out: bufio.NewWriter(os.Stdout)}
	for {
		var r benchRun
		if err := p.recv(&r); err != nil {
			if errors.Is(err, io.EOF) {
				return
			}
			t.Fatalf("read run: %v", err)
		}
		if r.Type == "quit" {
			return
		}
		timeout := time.Duration(r.Timeout) * time.Second
		if timeout <= 0 {
			timeout = 15 * time.Minute
		}
		ctx, cancel := context.WithTimeout(context.Background(), timeout)
		d := p.runOne(ctx, r)
		cancel()
		if err := p.send(d); err != nil {
			t.Fatalf("write done: %v", err)
		}
	}
}
