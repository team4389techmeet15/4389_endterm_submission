//go:build darwin

package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
)

// The app and the host exchange one JSON object per line. The host answers
// each request with a response that carries the request's ID.
//
// The protocol has no address field, no token for the host and no PID. The
// host trusts a connection because it checked the peer's code signature,
// never because of a request field. The host's first line on a lease carries
// a nonce, and every request on that lease repeats it. The nonce grants
// nothing: it only shows that the request was written after that first line.
// The host never logs it.

// maxLine is the longest request line in bytes, without its newline.
const maxLine = 64 << 10

const (
	opLease   = "lease"
	opStatus  = "status"
	opApply   = "apply"
	opRestart = "restart"
	// opOpenBrowser opens the wallet browser through Tor (browser.go).
	opOpenBrowser = "open_browser"
)

const (
	serviceTor      = "tor"
	serviceSim      = "sim"
	serviceLocalnet = "localnet"
	serviceHelios   = "helios"
	serviceDetector = "detector"
	// serviceDocreader reads attached documents outside the app (Proposal DA-140).
	serviceDocreader = "docreader"
)

const (
	chainSepolia = 11155111
	chainLocal   = 31337
)

const (
	codeForbidden      = "forbidden"
	codeBusy           = "busy"
	codeBadRequest     = "bad_request"
	codeBadSettings    = "bad_settings"
	codeUnknownService = "unknown_service"
)

const (
	stateOff      = "off"
	stateStarting = "starting"
	stateReady    = "ready"
	stateStopped  = "stopped"
	stateMissing  = "missing"
)

const (
	reasonExited        = "exited"
	reasonRestartLimit  = "restart_limit"
	reasonPortNotOwned  = "port_not_owned"
	reasonOpenListener  = "open_listener"
	reasonPortTaken     = "port_taken"
	reasonBadSettings   = "bad_settings"
	reasonNotBundled    = "not_bundled"
	reasonChainMismatch = "chain_mismatch"
	reasonBehind        = "behind"
	reasonStartFailed   = "start_failed"
)

type request struct {
	ID      uint64          `json:"id"`
	Nonce   string          `json:"nonce,omitempty"`
	Op      string          `json:"op"`
	Service string          `json:"service,omitempty"`
	Apply   *applyRequest   `json:"apply,omitempty"`
	Browser *browserRequest `json:"browser,omitempty"`
}

type applyRequest struct {
	Service     string `json:"service,omitempty"`
	On          bool   `json:"on,omitempty"`
	ChainID     uint64 `json:"chainId,omitempty"`
	Port        int    `json:"port,omitempty"`
	ExecToken   string `json:"execToken,omitempty"`
	BeaconToken string `json:"beaconToken,omitempty"`
	Checkpoint  string `json:"checkpoint,omitempty"`
	// DetectorKey is a credential. It never reaches a file, a log, argv or
	// the environment.
	DetectorKey secret `json:"detectorKey,omitempty"`
	// DocreaderKey is the document reader's session key (Proposal DA-140), a credential
	// like DetectorKey.
	DocreaderKey secret `json:"docreaderKey,omitempty"`
	ResetState   bool   `json:"resetState,omitempty"`
	ForkMode     bool   `json:"forkMode,omitempty"`
}

// secret is a credential, nil when absent. It is a pointer because fmt never
// prints the string a pointer points to, with any verb and at any depth: not
// through an unexported field, and not on its bad-verb path, which skips
// Format and String methods. Formatting a request, or a value that holds
// one, prints an address instead of the key.
type secret *string

type serviceStatus struct {
	Service          string `json:"service"`
	State            string `json:"state"`
	Reason           string `json:"reason,omitempty"`
	Addr             string `json:"addr,omitempty"`
	Progress         int    `json:"progress,omitempty"`
	CheckpointCached bool   `json:"checkpointCached,omitempty"`
	Restarts         int    `json:"restarts,omitempty"`
	Generation       uint64 `json:"generation,omitempty"`
}

type response struct {
	ID       uint64          `json:"id"`
	OK       bool            `json:"ok"`
	Code     string          `json:"code,omitempty"`
	Services []serviceStatus `json:"services,omitempty"`
	// Nonce is set only in the host's first line on a lease.
	Nonce string `json:"nonce,omitempty"`
}

var errLineTooLong = errors.New("request line is longer than 64 KiB")

// refusal is a refused request and the response code to send. Its text names
// fields but never quotes a request value: the host logs refusals, and a
// value can be a credential.
type refusal struct {
	code string
	why  string
}

func (r *refusal) Error() string { return r.code + ": " + r.why }

func refuse(code, format string, args ...any) error {
	return &refusal{code: code, why: fmt.Sprintf(format, args...)}
}

// refusalCode is the response code for an error from readRequest or validate.
func refusalCode(err error) string {
	if err == nil {
		return ""
	}
	var r *refusal
	if errors.As(err, &r) {
		return r.code
	}
	return codeBadRequest
}

// readRequest reads and checks one request line. It returns io.EOF when the
// stream ends between lines. After errLineTooLong or a read error the stream
// is out of step, and the caller closes it. A refused request that decoded
// comes back with only its ID and nonce set, so the caller can check the
// nonce and the reply can carry the ID. validate does not check the nonce:
// the lease compares it with the one it sent.
func readRequest(r *bufio.Reader) (request, error) {
	line, err := readLine(r)
	if err != nil {
		return request{}, err
	}
	req, err := decodeRequest(line)
	if err != nil {
		return request{}, err
	}
	if err := req.validate(); err != nil {
		return request{ID: req.ID, Nonce: req.Nonce}, err
	}
	return req, nil
}

func readLine(r *bufio.Reader) ([]byte, error) {
	var line []byte
	for {
		chunk, err := r.ReadSlice('\n')
		line = append(line, chunk...)
		n := len(line)
		if err == nil {
			n--
		}
		if n > maxLine {
			return nil, errLineTooLong
		}
		switch {
		case err == nil:
			return line[:n], nil
		case errors.Is(err, bufio.ErrBufferFull):
		case errors.Is(err, io.EOF) && len(line) == 0:
			return nil, io.EOF
		case errors.Is(err, io.EOF):
			return nil, io.ErrUnexpectedEOF
		default:
			return nil, err
		}
	}
}

func decodeRequest(line []byte) (request, error) {
	keys := json.NewDecoder(bytes.NewReader(line))
	keys.UseNumber()
	if err := checkKeys(keys, reflect.TypeFor[request](), "request"); err != nil {
		return request{}, err
	}
	if _, err := keys.Token(); !errors.Is(err, io.EOF) {
		return request{}, refuse(codeBadRequest, "data after the request")
	}

	var req request
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			return request{}, refuse(codeBadRequest, "request.%s has the wrong type", te.Field)
		}
		return request{}, refuse(codeBadRequest, "malformed request")
	}
	return req, nil
}

// checkKeys walks one JSON value of type t. It refuses what encoding/json
// accepts quietly: a key in another letter case, a repeated key (where the
// last one wins), and null.
func checkKeys(dec *json.Decoder, t reflect.Type, path string) error {
	tok, err := dec.Token()
	if err != nil {
		return malformed(err)
	}
	if tok == nil {
		return refuse(codeBadRequest, "%s is null", path)
	}
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		if _, ok := tok.(json.Delim); ok {
			return refuse(codeBadRequest, "%s has the wrong type", path)
		}
		return nil
	}
	if tok != json.Delim('{') {
		return refuse(codeBadRequest, "%s is not an object", path)
	}
	fields := jsonFields(t)
	seen := make(map[string]bool, len(fields))
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return malformed(err)
		}
		key, _ := tok.(string)
		ft, ok := fields[key]
		if !ok {
			return refuse(codeBadRequest, "unknown field in %s", path)
		}
		if seen[key] {
			return refuse(codeBadRequest, "duplicate field %s.%s", path, key)
		}
		seen[key] = true
		if err := checkKeys(dec, ft, path+"."+key); err != nil {
			return err
		}
	}
	if _, err := dec.Token(); err != nil {
		return malformed(err)
	}
	return nil
}

func jsonFields(t reflect.Type) map[string]reflect.Type {
	fields := make(map[string]reflect.Type, t.NumField())
	for f := range t.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name != "" && name != "-" {
			fields[name] = f.Type
		}
	}
	return fields
}

func malformed(err error) error {
	var se *json.SyntaxError
	if errors.As(err, &se) {
		return refuse(codeBadRequest, "malformed JSON at byte %d", se.Offset)
	}
	return refuse(codeBadRequest, "malformed JSON")
}

func (r request) validate() error {
	if r.ID == 0 {
		return refuse(codeBadRequest, "id must be at least 1")
	}
	switch r.Op {
	case opLease, opStatus:
		if r.Service != "" || r.Apply != nil || r.Browser != nil {
			return refuse(codeBadRequest, "%s takes no service, no apply and no browser", r.Op)
		}
	case opOpenBrowser:
		if r.Service != "" || r.Apply != nil {
			return refuse(codeBadRequest, "open_browser takes no service and no apply")
		}
		if r.Browser == nil {
			return refuse(codeBadRequest, "open_browser needs a browser object")
		}
		return r.Browser.validate()
	case opApply:
		if r.Browser != nil {
			return refuse(codeBadRequest, "apply takes no browser")
		}
		if r.Service != "" {
			return refuse(codeBadRequest, "apply names its service inside apply")
		}
		if r.Apply == nil {
			return refuse(codeBadRequest, "apply needs an apply object")
		}
		return r.Apply.validate()
	case opRestart:
		if r.Apply != nil || r.Browser != nil {
			return refuse(codeBadRequest, "restart takes no apply and no browser")
		}
		if !knownService(r.Service) {
			return refuse(codeUnknownService, "unknown service")
		}
	default:
		return refuse(codeBadRequest, "unknown op")
	}
	return nil
}

// validate checks every field of an apply. An apply that turns a service off
// carries only the service name. One that turns it on sets only the fields
// of that service, each within its rule.
func (a applyRequest) validate() error {
	if !knownService(a.Service) {
		return refuse(codeUnknownService, "unknown service")
	}
	if !a.On {
		if a != (applyRequest{Service: a.Service}) {
			return refuse(codeBadSettings, "an off apply for %s carries settings", a.Service)
		}
		return nil
	}
	rest := a
	switch a.Service {
	case serviceSim:
		if a.ChainID != chainSepolia && a.ChainID != chainLocal {
			return refuse(codeBadSettings, "sim chainId must be 11155111 or 31337")
		}
		rest.ChainID = 0
	case serviceLocalnet:
		if a.Port != 0 && (a.Port < 1024 || a.Port > 65535) {
			return refuse(codeBadSettings, "localnet port must be 0 or 1024 to 65535")
		}
		rest.Port, rest.ResetState, rest.ForkMode = 0, false, false
	case serviceHelios:
		if !lowerHex(a.ExecToken, 32) || !lowerHex(a.BeaconToken, 32) {
			return refuse(codeBadSettings, "helios execToken and beaconToken must be 32 lowercase hex digits")
		}
		if a.Checkpoint != "" && !(strings.HasPrefix(a.Checkpoint, "0x") && lowerHex(a.Checkpoint[2:], 64)) {
			return refuse(codeBadSettings, "helios checkpoint must be empty or 0x and 64 lowercase hex digits")
		}
		rest.ExecToken, rest.BeaconToken, rest.Checkpoint = "", "", ""
	case serviceDetector:
		if a.DetectorKey == nil || !lowerHex(*a.DetectorKey, 64) {
			return refuse(codeBadSettings, "detector detectorKey must be 64 lowercase hex digits")
		}
		rest.DetectorKey = nil
	case serviceDocreader:
		if a.DocreaderKey == nil || !lowerHex(*a.DocreaderKey, 64) {
			return refuse(codeBadSettings, "docreader docreaderKey must be 64 lowercase hex digits")
		}
		rest.DocreaderKey = nil
	}
	if rest != (applyRequest{Service: a.Service, On: true}) {
		return refuse(codeBadSettings, "a field that does not belong to %s is set", a.Service)
	}
	return nil
}

func knownService(s string) bool {
	switch s {
	case serviceTor, serviceSim, serviceLocalnet, serviceHelios, serviceDetector, serviceDocreader:
		return true
	}
	return false
}

func lowerHex(s string, n int) bool {
	if len(s) != n {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
