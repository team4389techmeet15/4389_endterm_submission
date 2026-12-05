//go:build darwin

package main

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const goldenPath = "testdata/protocol.golden.json"

var (
	hex32 = strings.Repeat("0123456789abcdef", 2)
	hex64 = strings.Repeat("0123456789abcdef", 4)
)

func readOne(line string) (request, error) {
	return readRequest(bufio.NewReader(strings.NewReader(line)))
}

func keyOf(s string) secret { return &s }

func TestReadRequestRejectsUnknownFields(t *testing.T) {
	for _, line := range []string{
		`{"op":"status","token":"x"}`,
		`{"id":1,"op":"status","token":"x"}`,
		`{"id":1,"op":"status","pid":42}`,
		`{"id":1,"op":"status","addr":"127.0.0.1:9050"}`,
		`{"id":1,"op":"status","":1}`,
		`{"id":1,"op":"apply","apply":{"service":"tor","on":true,"addr":"127.0.0.1:9050"}}`,
		`{"id":1,"op":"apply","apply":{"service":"tor","on":true,"token":"x"}}`,
		`{"id":1,"op":"apply","apply":{"service":"tor","on":true,"argv":["/bin/sh"]}}`,
		// Tag drift between app and host.
		`{"id":1,"op":"apply","apply":{"service":"sim","on":true,"chainID":31337}}`,
		// encoding/json alone folds these onto id, op and service.
		`{"ID":1,"op":"status"}`,
		`{"id":1,"Nonce":"x","op":"status"}`,
		`{"id":1,"OP":"status"}`,
		`{"id":1,"op":"status","Op":"apply"}`,
		`{"id":1,"op":"apply","apply":{"Service":"tor","on":true}}`,
	} {
		_, err := readOne(line + "\n")
		if err == nil {
			t.Errorf("%s: accepted", line)
			continue
		}
		if code := refusalCode(err); code != codeBadRequest {
			t.Errorf("%s: code %q, want %q", line, code, codeBadRequest)
		}
		if !strings.Contains(err.Error(), "unknown field") {
			t.Errorf("%s: %v, want an unknown field refusal", line, err)
		}
	}
}

func TestReadRequestRejectsDuplicateKeys(t *testing.T) {
	for _, line := range []string{
		`{"id":1,"op":"status","op":"status"}`,
		`{"id":1,"op":"status","op":"apply"}`,
		`{"id":1,"id":2,"op":"status"}`,
		`{"id":1,"nonce":"a","nonce":"b","op":"status"}`,
		`{"id":1,"op":"restart","service":"llama","service":"tor"}`,
		// encoding/json alone keeps the last value, which here passes validation.
		`{"id":1,"op":"apply","apply":{"service":"sim","on":true,"chainId":1,"chainId":31337}}`,
		`{"id":1,"op":"apply","apply":{"service":"sim","on":true,"chainId":31337,"chainId":1}}`,
		`{"id":1,"op":"apply","apply":{"service":"sim","on":true,"chainId":1},"apply":{"service":"sim","on":true,"chainId":31337}}`,
	} {
		_, err := readOne(line + "\n")
		if err == nil {
			t.Errorf("%s: accepted", line)
			continue
		}
		if code := refusalCode(err); code != codeBadRequest {
			t.Errorf("%s: code %q, want %q", line, code, codeBadRequest)
		}
		if !strings.Contains(err.Error(), "duplicate field") {
			t.Errorf("%s: %v, want a duplicate field refusal", line, err)
		}
	}
}

// padded returns a valid status request line of n bytes before its newline.
func padded(n int) string {
	const valid = `{"id":1,"op":"status"}`
	return valid + strings.Repeat(" ", n-len(valid)) + "\n"
}

// endlessReader yields 'a' with no newline until limit, then io.EOF.
type endlessReader struct{ n, limit int }

func (r *endlessReader) Read(p []byte) (int, error) {
	if r.n >= r.limit {
		return 0, io.EOF
	}
	k := min(len(p), r.limit-r.n)
	for i := range k {
		p[i] = 'a'
	}
	r.n += k
	return k, nil
}

func TestReadRequestLineLimit(t *testing.T) {
	if _, err := readOne(padded(maxLine)); err != nil {
		t.Fatalf("line of maxLine bytes: %v", err)
	}
	if _, err := readOne(padded(maxLine + 1)); !errors.Is(err, errLineTooLong) {
		t.Fatalf("65537-byte line: %v, want errLineTooLong", err)
	}
	src := &endlessReader{limit: 4 * maxLine}
	if _, err := readRequest(bufio.NewReader(src)); !errors.Is(err, errLineTooLong) {
		t.Fatalf("endless line: %v, want errLineTooLong", err)
	}
	if src.n > maxLine+8192 {
		t.Fatalf("read %d bytes of an endless line, want at most maxLine plus one buffer", src.n)
	}
}

func TestReadRequestFraming(t *testing.T) {
	r := bufio.NewReader(strings.NewReader(
		`{"id":1,"op":"lease"}` + "\n" +
			`{"id":2,"op":"apply","apply":{"service":"sim","on":true,"chainId":1}}` + "\n" +
			`{"id":3,"op":"status"}` + "\n"))
	if got, err := readRequest(r); err != nil || got != (request{ID: 1, Op: opLease}) {
		t.Fatalf("first line: %+v, %v", got, err)
	}
	got, err := readRequest(r)
	if refusalCode(err) != codeBadSettings || got != (request{ID: 2}) {
		t.Fatalf("refused line: %+v, %v; want only ID 2 and bad_settings", got, err)
	}
	if got, err := readRequest(r); err != nil || got != (request{ID: 3, Op: opStatus}) {
		t.Fatalf("line after a refusal: %+v, %v", got, err)
	}
	if _, err := readRequest(r); err != io.EOF {
		t.Fatalf("end of stream: %v, want io.EOF", err)
	}

	if _, err := readOne(`{"id":1,"op":"status"}`); err != io.ErrUnexpectedEOF {
		t.Fatalf("line without newline: %v, want io.ErrUnexpectedEOF", err)
	}
	if _, err := readOne(""); err != io.EOF {
		t.Fatalf("empty stream: %v, want io.EOF", err)
	}
	for _, line := range []string{
		"",
		`{"id":1,"op":"status"} {"id":2,"op":"status"}`,
		`{"id":1,"op":"status"}{"id":2,"op":"apply","apply":{"service":"tor","on":true}}`,
		`{"id":1,"op":"status"}x`,
		`{"id":1,"op":"status"}}`,
	} {
		if _, err := readOne(line + "\n"); refusalCode(err) != codeBadRequest {
			t.Errorf("%q: %v, want bad_request", line, err)
		}
	}
}

func TestReadRequestRejectsWrongTypes(t *testing.T) {
	for _, tc := range []struct{ line, why string }{
		{`{"id":"1","op":"status"}`, "request.id has the wrong type"},
		{`{"id":-1,"op":"status"}`, "request.id has the wrong type"},
		{`{"id":1.5,"op":"status"}`, "request.id has the wrong type"},
		{`{"id":1e3,"op":"status"}`, "request.id has the wrong type"},
		{`{"id":18446744073709551616,"op":"status"}`, "request.id has the wrong type"},
		{`{"id":true,"op":"status"}`, "request.id has the wrong type"},
		{`{"id":null,"op":"status"}`, "request.id is null"},
		{`{"id":1,"op":1}`, "request.op has the wrong type"},
		{`{"id":1,"op":null}`, "request.op is null"},
		{`{"id":1,"nonce":1,"op":"status"}`, "request.nonce has the wrong type"},
		{`{"id":1,"nonce":null,"op":"status"}`, "request.nonce is null"},
		{`{"id":1,"nonce":["x"],"op":"status"}`, "request.nonce has the wrong type"},
		{`{"id":1,"op":["status"]}`, "request.op has the wrong type"},
		{`{"id":1,"op":{"status":true}}`, "request.op has the wrong type"},
		{`{"id":1,"op":"restart","service":["tor"]}`, "request.service has the wrong type"},
		{`{"id":1,"op":"apply","apply":"tor"}`, "request.apply is not an object"},
		{`{"id":1,"op":"apply","apply":["tor"]}`, "request.apply is not an object"},
		{`{"id":1,"op":"apply","apply":null}`, "request.apply is null"},
		{`{"id":1,"op":"apply","apply":{"service":"tor","on":"true"}}`, "request.apply.on has the wrong type"},
		{`{"id":1,"op":"apply","apply":{"service":"tor","on":1}}`, "request.apply.on has the wrong type"},
		{`{"id":1,"op":"apply","apply":{"service":"tor","on":null}}`, "request.apply.on is null"},
		{`{"id":1,"op":"apply","apply":{"service":"sim","on":true,"chainId":"11155111"}}`, "request.apply.chainId has the wrong type"},
		{`{"id":1,"op":"apply","apply":{"service":"sim","on":true,"chainId":-1}}`, "request.apply.chainId has the wrong type"},
		{`{"id":1,"op":"apply","apply":{"service":"sim","on":true,"chainId":11155111.0}}`, "request.apply.chainId has the wrong type"},
		{`{"id":1,"op":"apply","apply":{"service":"sim","on":true,"chainId":18446744073709551616}}`, "request.apply.chainId has the wrong type"},
		{`{"id":1,"op":"apply","apply":{"service":"localnet","on":true,"port":"8545"}}`, "request.apply.port has the wrong type"},
		{`{"id":1,"op":"apply","apply":{"service":"localnet","on":true,"port":8545.5}}`, "request.apply.port has the wrong type"},
		{`{"id":1,"op":"apply","apply":{"service":"localnet","on":true,"port":1e4}}`, "request.apply.port has the wrong type"},
		{`{"id":1,"op":"apply","apply":{"service":"localnet","on":true,"port":99999999999999999999}}`, "request.apply.port has the wrong type"},
		{`{"id":1,"op":"apply","apply":{"service":"localnet","on":true,"resetState":"yes"}}`, "request.apply.resetState has the wrong type"},
		{`{"id":1,"op":"apply","apply":{"service":"helios","on":true,"execToken":123}}`, "request.apply.execToken has the wrong type"},
		{`{"id":1,"op":"apply","apply":{"service":"detector","on":true,"detectorKey":{"k":1}}}`, "request.apply.detectorKey has the wrong type"},
		{`[{"id":1,"op":"status"}]`, "request is not an object"},
		{`"status"`, "request is not an object"},
		{`1`, "request is not an object"},
		{`null`, "request is null"},
		{`{"id":1,"op":"status"`, "malformed JSON"},
		{`{"id":1,"op":"status",}`, "malformed JSON"},
		{`{'id':1,'op':'status'}`, "malformed JSON"},
	} {
		_, err := readOne(tc.line + "\n")
		if refusalCode(err) != codeBadRequest || !strings.Contains(err.Error(), tc.why) {
			t.Errorf("%s: %v, want bad_request: %s", tc.line, err, tc.why)
		}
	}
}

func TestReadRequestValidatesEachOp(t *testing.T) {
	for _, tc := range []struct {
		line string
		want request
		code string
	}{
		{`{"id":7,"op":"lease"}`, request{ID: 7, Op: opLease}, ""},
		{`{"id":7,"op":"status"}`, request{ID: 7, Op: opStatus}, ""},
		{`{"id":7,"op":"restart","service":"helios"}`, request{ID: 7, Op: opRestart, Service: serviceHelios}, ""},
		{`{"op":"status"}`, request{}, codeBadRequest},
		{`{"id":0,"op":"status"}`, request{}, codeBadRequest},
		{`{"id":7}`, request{ID: 7}, codeBadRequest},
		{`{"id":7,"op":""}`, request{ID: 7}, codeBadRequest},
		{`{"id":7,"op":"exec"}`, request{ID: 7}, codeBadRequest},
		{`{"id":7,"op":"LEASE"}`, request{ID: 7}, codeBadRequest},
		{`{"id":7,"op":"status; reboot"}`, request{ID: 7}, codeBadRequest},
		{`{"id":7,"op":"lease","service":"tor"}`, request{ID: 7}, codeBadRequest},
		{`{"id":7,"op":"status","service":"tor"}`, request{ID: 7}, codeBadRequest},
		{`{"id":7,"op":"lease","apply":{"service":"tor","on":true}}`, request{ID: 7}, codeBadRequest},
		{`{"id":7,"op":"status","apply":{"service":"tor","on":true}}`, request{ID: 7}, codeBadRequest},
		{`{"id":7,"op":"apply"}`, request{ID: 7}, codeBadRequest},
		{`{"id":7,"op":"apply","service":"tor","apply":{"service":"tor","on":true}}`, request{ID: 7}, codeBadRequest},
		{`{"id":7,"op":"restart","service":"tor","apply":{"service":"tor","on":true}}`, request{ID: 7}, codeBadRequest},
		{`{"id":7,"op":"restart"}`, request{ID: 7}, codeUnknownService},
		{`{"id":7,"op":"restart","service":"llama"}`, request{ID: 7}, codeUnknownService},
		{`{"id":7,"op":"restart","service":"tor$(id)"}`, request{ID: 7}, codeUnknownService},
		{`{"id":7,"op":"apply","apply":{"service":"llama","on":true}}`, request{ID: 7}, codeUnknownService},
		{`{"id":7,"op":"apply","apply":{"service":"sim","on":true,"chainId":1}}`, request{ID: 7}, codeBadSettings},
	} {
		got, err := readOne(tc.line + "\n")
		if code := refusalCode(err); code != tc.code {
			t.Errorf("%s: code %q (%v), want %q", tc.line, code, err, tc.code)
		}
		if got != tc.want {
			t.Errorf("%s: got %+v, want %+v", tc.line, got, tc.want)
		}
	}

	got, err := readOne(`{"id":7,"op":"apply","apply":{"service":"sim","on":true,"chainId":31337}}` + "\n")
	want := request{ID: 7, Op: opApply, Apply: &applyRequest{Service: serviceSim, On: true, ChainID: 31337}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("apply: %+v, %v", got, err)
	}
}

func TestApplyValidation(t *testing.T) {
	upper32 := strings.ToUpper(hex32)
	cp := "0x" + hex64
	helios := func(exec, beacon, checkpoint string) applyRequest {
		return applyRequest{Service: serviceHelios, On: true, ExecToken: exec, BeaconToken: beacon, Checkpoint: checkpoint}
	}
	detector := func(key string) applyRequest {
		return applyRequest{Service: serviceDetector, On: true, DetectorKey: keyOf(key)}
	}
	localnet := func(port int) applyRequest { return applyRequest{Service: serviceLocalnet, On: true, Port: port} }
	sim := func(chain uint64) applyRequest { return applyRequest{Service: serviceSim, On: true, ChainID: chain} }
	tor := applyRequest{Service: serviceTor, On: true}
	with := func(a applyRequest, f func(*applyRequest)) applyRequest { f(&a); return a }

	for _, tc := range []struct {
		name string
		a    applyRequest
		code string
	}{
		{"sim chain 1", sim(1), codeBadSettings},
		{"sim sepolia", sim(11155111), ""},
		{"sim local chain", sim(31337), ""},
		{"sim chain 0", sim(0), codeBadSettings},
		{"sim holesky", sim(17000), codeBadSettings},
		{"sim max chain", sim(math.MaxUint64), codeBadSettings},

		{"localnet port 80", localnet(80), codeBadSettings},
		{"localnet port 0", localnet(0), ""},
		{"localnet port 65536", localnet(65536), codeBadSettings},
		{"localnet port 1023", localnet(1023), codeBadSettings},
		{"localnet port 1024", localnet(1024), ""},
		{"localnet port 65535", localnet(65535), ""},
		{"localnet port -1", localnet(-1), codeBadSettings},
		{"localnet max port", localnet(math.MaxInt), codeBadSettings},
		{"localnet min port", localnet(math.MinInt), codeBadSettings},
		{"localnet fork", with(localnet(0), func(a *applyRequest) { a.ForkMode = true }), ""},
		{"localnet reset", with(localnet(0), func(a *applyRequest) { a.ResetState = true }), ""},

		{"helios token ZZ", helios("ZZ", hex32, ""), codeBadSettings},
		{"helios lowercase tokens", helios(hex32, hex32, ""), ""},
		{"helios uppercase exec token", helios(upper32, hex32, ""), codeBadSettings},
		{"helios uppercase beacon token", helios(hex32, upper32, ""), codeBadSettings},
		{"helios empty exec token", helios("", hex32, ""), codeBadSettings},
		{"helios empty beacon token", helios(hex32, "", ""), codeBadSettings},
		{"helios 31-digit token", helios(hex32[:31], hex32, ""), codeBadSettings},
		{"helios 33-digit token", helios(hex32+"a", hex32, ""), codeBadSettings},
		{"helios token with newline", helios(hex32[:31]+"\n", hex32, ""), codeBadSettings},
		{"helios token with trailing newline", helios(hex32+"\n", hex32, ""), codeBadSettings},
		{"helios token with NUL", helios(hex32[:31]+"\x00", hex32, ""), codeBadSettings},
		{"helios token shell", helios("$(touch /tmp/x)0123456789abcdef", hex32, ""), codeBadSettings},
		{"helios token backticks", helios("`id`"+hex32[:28], hex32, ""), codeBadSettings},
		{"helios token fullwidth digit", helios(hex32[:29]+"\uff10", hex32, ""), codeBadSettings},
		{"helios oversized token", helios(strings.Repeat("a", 60<<10), hex32, ""), codeBadSettings},
		{"helios checkpoint", helios(hex32, hex32, cp), ""},
		{"helios checkpoint 63 digits", helios(hex32, hex32, "0x"+hex64[:63]), codeBadSettings},
		{"helios checkpoint 65 digits", helios(hex32, hex32, cp+"a"), codeBadSettings},
		{"helios checkpoint 0x only", helios(hex32, hex32, "0x"), codeBadSettings},
		{"helios checkpoint no prefix", helios(hex32, hex32, hex64), codeBadSettings},
		{"helios checkpoint no prefix 66", helios(hex32, hex32, hex64+"ab"), codeBadSettings},
		{"helios checkpoint 0X", helios(hex32, hex32, "0X"+hex64), codeBadSettings},
		{"helios checkpoint uppercase", helios(hex32, hex32, "0x"+strings.ToUpper(hex64)), codeBadSettings},
		{"helios checkpoint trailing newline", helios(hex32, hex32, cp+"\n"), codeBadSettings},
		{"helios checkpoint shell", helios(hex32, hex32, "0x"+hex64[:60]+";id;"), codeBadSettings},
		{"helios checkpoint oversized", helios(hex32, hex32, "0x"+strings.Repeat("a", 60<<10)), codeBadSettings},

		{"detector key 63 digits", detector(hex64[:63]), codeBadSettings},
		{"detector key 64 digits", detector(hex64), ""},
		{"detector key 65 digits", detector(hex64 + "a"), codeBadSettings},
		{"detector key empty", detector(""), codeBadSettings},
		{"detector key uppercase", detector(strings.ToUpper(hex64)), codeBadSettings},
		{"detector key 0x", detector("0x" + hex64[:62]), codeBadSettings},
		{"detector key NUL", detector(hex64[:63] + "\x00"), codeBadSettings},
		{"detector key pipe", detector(hex64[:62] + "|x"), codeBadSettings},

		{"tor", tor, ""},
		{"tor chain 1", with(tor, func(a *applyRequest) { a.ChainID = 1 }), codeBadSettings},
		{"tor port", with(tor, func(a *applyRequest) { a.Port = 9050 }), codeBadSettings},
		{"tor fork", with(tor, func(a *applyRequest) { a.ForkMode = true }), codeBadSettings},
		{"tor reset", with(tor, func(a *applyRequest) { a.ResetState = true }), codeBadSettings},
		{"tor exec token", with(tor, func(a *applyRequest) { a.ExecToken = hex32 }), codeBadSettings},
		{"tor beacon token", with(tor, func(a *applyRequest) { a.BeaconToken = hex32 }), codeBadSettings},
		{"tor checkpoint", with(tor, func(a *applyRequest) { a.Checkpoint = cp }), codeBadSettings},
		{"tor detector key", with(tor, func(a *applyRequest) { a.DetectorKey = keyOf(hex64) }), codeBadSettings},
		{"sim port", with(sim(31337), func(a *applyRequest) { a.Port = 8545 }), codeBadSettings},
		{"sim reset", with(sim(31337), func(a *applyRequest) { a.ResetState = true }), codeBadSettings},
		{"sim exec token", with(sim(31337), func(a *applyRequest) { a.ExecToken = hex32 }), codeBadSettings},
		{"sim checkpoint", with(sim(31337), func(a *applyRequest) { a.Checkpoint = cp }), codeBadSettings},
		{"localnet chain", with(localnet(0), func(a *applyRequest) { a.ChainID = 31337 }), codeBadSettings},
		{"localnet detector key", with(localnet(0), func(a *applyRequest) { a.DetectorKey = keyOf(hex64) }), codeBadSettings},
		{"helios chain", with(helios(hex32, hex32, ""), func(a *applyRequest) { a.ChainID = 11155111 }), codeBadSettings},
		{"helios port", with(helios(hex32, hex32, ""), func(a *applyRequest) { a.Port = 8545 }), codeBadSettings},
		{"helios reset", with(helios(hex32, hex32, ""), func(a *applyRequest) { a.ResetState = true }), codeBadSettings},
		{"helios detector key", with(helios(hex32, hex32, ""), func(a *applyRequest) { a.DetectorKey = keyOf(hex64) }), codeBadSettings},
		{"detector chain", with(detector(hex64), func(a *applyRequest) { a.ChainID = 31337 }), codeBadSettings},
		{"detector port", with(detector(hex64), func(a *applyRequest) { a.Port = 8545 }), codeBadSettings},
		{"detector exec token", with(detector(hex64), func(a *applyRequest) { a.ExecToken = hex32 }), codeBadSettings},

		// An off apply carries its service name and nothing else.
		{"tor off", applyRequest{Service: serviceTor}, ""},
		{"sim off", applyRequest{Service: serviceSim}, ""},
		{"localnet off", applyRequest{Service: serviceLocalnet}, ""},
		{"helios off", applyRequest{Service: serviceHelios}, ""},
		{"detector off", applyRequest{Service: serviceDetector}, ""},
		{"tor off with chain", applyRequest{Service: serviceTor, ChainID: 1}, codeBadSettings},
		{"sim off with chain", applyRequest{Service: serviceSim, ChainID: 31337}, codeBadSettings},
		{"localnet off with port", applyRequest{Service: serviceLocalnet, Port: 1024}, codeBadSettings},
		{"localnet off with fork", applyRequest{Service: serviceLocalnet, ForkMode: true}, codeBadSettings},
		{"localnet off with reset", applyRequest{Service: serviceLocalnet, ResetState: true}, codeBadSettings},
		{"helios off with tokens", applyRequest{Service: serviceHelios, ExecToken: hex32, BeaconToken: hex32}, codeBadSettings},
		{"helios off with checkpoint", applyRequest{Service: serviceHelios, Checkpoint: cp}, codeBadSettings},
		{"detector off with key", applyRequest{Service: serviceDetector, DetectorKey: keyOf(hex64)}, codeBadSettings},
		// A present but empty key is still a key field that does not belong.
		{"detector off with empty key", applyRequest{Service: serviceDetector, DetectorKey: keyOf("")}, codeBadSettings},
		{"tor with empty key", with(tor, func(a *applyRequest) { a.DetectorKey = keyOf("") }), codeBadSettings},
		{"detector without key", applyRequest{Service: serviceDetector, On: true}, codeBadSettings},

		{"service llama", applyRequest{Service: "llama", On: true}, codeUnknownService},
		{"service llama off", applyRequest{Service: "llama"}, codeUnknownService},
		{"service empty", applyRequest{On: true}, codeUnknownService},
		{"service uppercase", applyRequest{Service: "TOR", On: true}, codeUnknownService},
		{"service trailing space", applyRequest{Service: "tor ", On: true}, codeUnknownService},
		{"service trailing newline", applyRequest{Service: "tor\n", On: true}, codeUnknownService},
		{"service NUL", applyRequest{Service: "sim\x00", On: true}, codeUnknownService},
		{"service shell", applyRequest{Service: "tor;id", On: true}, codeUnknownService},
		{"service path", applyRequest{Service: "../tor", On: true}, codeUnknownService},
		{"service oversized", applyRequest{Service: strings.Repeat("tor", 20<<10), On: true}, codeUnknownService},
	} {
		err := tc.a.validate()
		if code := refusalCode(err); code != tc.code {
			t.Errorf("%s: code %q (%v), want %q", tc.name, code, err, tc.code)
		}
	}
}

func TestProtocolHasNoTokenOrPID(t *testing.T) {
	seen := map[reflect.Type]bool{}
	var walk func(reflect.Type)
	walk = func(typ reflect.Type) {
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		if typ.Kind() != reflect.Struct || seen[typ] {
			return
		}
		seen[typ] = true
		for f := range typ.Fields() {
			tag, _, _ := strings.Cut(f.Tag.Get("json"), ",")
			for _, name := range []string{f.Name, tag} {
				lower := strings.ToLower(name)
				if lower == "token" {
					t.Errorf("%s.%s: the protocol has no token for the host", typ.Name(), f.Name)
				}
				for _, banned := range []string{"pid", "addr", "url", "host"} {
					if strings.Contains(lower, banned) {
						t.Errorf("%s.%s: the protocol has no %s field", typ.Name(), f.Name, banned)
					}
				}
			}
			walk(f.Type)
		}
	}
	walk(reflect.TypeFor[request]())
	if !seen[reflect.TypeFor[applyRequest]()] {
		t.Fatal("the walk did not reach applyRequest")
	}
}

// protocolGolden is the shape of the shared fixture. The app's host client
// tests read the same file.
type protocolGolden struct {
	Requests  []request  `json:"requests"`
	Responses []response `json:"responses"`
}

// goldenPlaceholder stands in the fixture for 64 hex digits, so the
// committed file holds no key-shaped value (team rule 3). A test that reads
// the fixture replaces each one with a synthetic value from a fixed seed.
const goldenPlaceholder = "@hex64@"

var keyShaped = regexp.MustCompile(`[0-9a-fA-F]{64}`)

func syntheticHex(rng *rand.Rand, digits int) string {
	b := make([]byte, digits/2)
	for i := range b {
		b[i] = byte(rng.Uint32())
	}
	return hex.EncodeToString(b)
}

// readGolden returns the fixture with each placeholder replaced.
func readGolden(t *testing.T) []byte {
	t.Helper()
	raw, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatal(err)
	}
	if keyShaped.Match(raw) {
		t.Fatalf("%s holds a key-shaped literal; write %s instead", goldenPath, goldenPlaceholder)
	}
	rng := rand.New(rand.NewPCG(20261127, 6))
	parts := bytes.Split(raw, []byte(goldenPlaceholder))
	if len(parts) == 1 {
		t.Fatalf("%s has no %s placeholder", goldenPath, goldenPlaceholder)
	}
	out := bytes.Clone(parts[0])
	for _, p := range parts[1:] {
		out = append(append(out, syntheticHex(rng, 64)...), p...)
	}
	return out
}

func TestProtocolForkModeGolden(t *testing.T) {
	var g protocolGolden
	if err := json.Unmarshal(readGolden(t), &g); err != nil {
		t.Fatal(err)
	}
	for _, req := range g.Requests {
		if req.Apply != nil && req.Apply.Service == serviceLocalnet && req.Apply.On && req.Apply.ForkMode {
			return
		}
	}
	t.Fatal("fixture lacks an enabled forkMode apply")
}

func TestProtocolGolden(t *testing.T) {
	raw := readGolden(t)
	var g protocolGolden
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&g); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if dec.More() {
		t.Fatal("data after the fixture object")
	}
	out, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	out = append(out, '\n')
	if !bytes.Equal(out, raw) {
		t.Fatalf("re-encoded fixture differs from %s:\n%s", goldenPath, out)
	}

	// The first response is the host's hello, and every request carries its nonce.
	hello := g.Responses[0]
	if hello.ID != 0 || !hello.OK || hello.Code != "" || hello.Services != nil || !lowerHex(hello.Nonce, 32) {
		t.Fatalf("the fixture's first response %+v is not a hello with a 32-digit nonce", hello)
	}
	ops := map[string]bool{}
	applied := map[string]bool{}
	var applies []applyRequest
	for _, req := range g.Requests {
		if req.Nonce != hello.Nonce {
			t.Errorf("fixture request %d does not carry the hello's nonce", req.ID)
		}
		line, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		got, err := readOne(string(line) + "\n")
		if err != nil {
			t.Errorf("fixture request %s: %v", line, err)
		}
		if !reflect.DeepEqual(got, req) {
			t.Errorf("fixture request %s read back as %+v", line, got)
		}
		ops[req.Op] = true
		if req.Apply != nil {
			applies = append(applies, *req.Apply)
			applied[req.Apply.Service] = true
		}
	}
	for _, op := range []string{opLease, opStatus, opApply, opRestart} {
		if !ops[op] {
			t.Errorf("fixture has no %s request", op)
		}
	}
	services := []string{serviceTor, serviceSim, serviceLocalnet, serviceHelios, serviceDetector}
	for _, s := range services {
		if !applied[s] {
			t.Errorf("fixture has no apply for %s", s)
		}
	}

	states := []string{stateOff, stateStarting, stateReady, stateStopped, stateMissing}
	reasons := []string{"", reasonExited, reasonRestartLimit, reasonPortNotOwned, reasonOpenListener, reasonPortTaken,
		reasonBadSettings, reasonNotBundled, reasonChainMismatch, reasonBehind, reasonStartFailed}
	codes := []string{"", codeForbidden, codeBusy, codeBadRequest, codeBadSettings, codeUnknownService}
	var statuses []serviceStatus
	fullStatus := false
	for _, resp := range g.Responses {
		if !slices.Contains(codes, resp.Code) {
			t.Errorf("fixture response code %q is not in the fixed set", resp.Code)
		}
		var names []string
		for _, s := range resp.Services {
			if !slices.Contains(states, s.State) || !slices.Contains(reasons, s.Reason) {
				t.Errorf("fixture status %+v is outside the fixed sets", s)
			}
			names = append(names, s.Service)
			statuses = append(statuses, s)
		}
		fullStatus = fullStatus || slices.Equal(names, services)
	}
	if !fullStatus {
		t.Error("fixture has no status response that lists every service in order")
	}

	// Every field must appear at least once, or the round trip does not pin its tag.
	requireEveryField(t, g.Requests)
	requireEveryField(t, applies)
	requireEveryField(t, g.Responses)
	requireEveryField(t, statuses)
}

func requireEveryField[T any](t *testing.T, vals []T) {
	t.Helper()
	typ := reflect.TypeFor[T]()
	for i := range typ.NumField() {
		set := slices.ContainsFunc(vals, func(v T) bool { return !reflect.ValueOf(v).Field(i).IsZero() })
		if !set {
			t.Errorf("fixture never sets %s.%s", typ.Name(), typ.Field(i).Name)
		}
	}
}

func TestRefusalNeverQuotesValues(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261127, 3))
	b := make([]byte, 32)
	for i := range b {
		b[i] = byte(rng.Uint32())
	}
	secret := hex.EncodeToString(b)
	upper := strings.ToUpper(secret)
	digits := strings.Map(func(r rune) rune { return '1' + r%9 }, secret[:24])

	for _, line := range []string{
		`{"id":1,"op":"apply","apply":{"service":"detector","on":true,"detectorKey":"` + upper + `"}}`,
		`{"id":1,"op":"apply","apply":{"service":"detector","on":true,"detectorKey":"` + secret + `a"}}`,
		`{"id":1,"op":"apply","apply":{"service":"tor","on":true,"detectorKey":"` + secret + `"}}`,
		`{"id":1,"op":"apply","apply":{"service":"detector","detectorKey":"` + secret + `"}}`,
		`{"id":1,"op":"apply","apply":{"service":"detector","on":true,"detectorKey":"` + secret + `\q"}}`,
		`{"id":1,"op":"apply","apply":{"service":"detector","on":true,"detectorKey":"` + secret + `"},"key":1}`,
		`{"id":1,"op":"apply","apply":{"service":"localnet","on":true,"port":"` + secret + `"}}`,
		`{"id":1,"op":"apply","apply":{"service":"sim","on":true,"chainId":` + digits + `}}`,
		`{"id":1,"op":"status","key":"` + secret + `"}`,
		`{"id":1,"nonce":"` + secret + `","op":"` + secret + `"}`,
		`{"id":1,"op":"status","` + secret + `":1}`,
		`{"id":1,"op":"` + secret + `"}`,
		`{"id":1,"op":"restart","service":"` + secret + `"}`,
		`{"id":1,"op":"status"}` + secret,
	} {
		_, err := readOne(line + "\n")
		if err == nil {
			t.Errorf("%s: accepted", line)
			continue
		}
		msg := err.Error()
		for _, v := range []string{secret[:16], secret[48:], upper[:16], digits[:16]} {
			if strings.Contains(msg, v) {
				t.Errorf("refusal %q quotes a request value", msg)
			}
		}
	}
}

func TestDetectorKeyNeverFormats(t *testing.T) {
	key := syntheticHex(rand.New(rand.NewPCG(20261127, 5)), 64)
	a := applyRequest{
		Service: serviceDetector, On: true, ChainID: chainLocal, Port: 1024,
		ExecToken: hex32, BeaconToken: hex32, Checkpoint: "0x" + hex64,
		DetectorKey: keyOf(key), ResetState: true,
	}
	if *a.DetectorKey != key {
		t.Fatal("the key value is lost")
	}
	req := request{ID: 1, Op: opApply, Apply: &a}
	// Unexported fields and fmt's bad-verb path skip Format and String methods.
	type holder struct {
		a applyRequest
		p *applyRequest
		r request
	}
	h := holder{a, &a, req}
	hexOfKey := hex.EncodeToString([]byte(key))
	marks := []string{key[:16], key[24:40], key[48:], strings.ToUpper(key[:16]), hexOfKey[:16], hexOfKey[64:80]}
	for _, v := range []any{
		a, &a, req, &req, h, &h, []applyRequest{a}, []*applyRequest{&a}, map[string]applyRequest{"a": a},
		a.DetectorKey, &a.DetectorKey, []any{a.DetectorKey}, struct{ k secret }{a.DetectorKey},
		// The supervisor keeps the request of a running service and passes it to each start.
		startInput{req: a, ports: []int{1024}}, &service{name: serviceDetector, on: true, req: a},
	} {
		outs := []string{fmt.Sprint(v), fmt.Sprintln(v), fmt.Errorf("e: %w %v", errors.New("x"), v).Error()}
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d", "%10.70s", "%-80v", "%U", "%c"} {
			outs = append(outs, fmt.Sprintf(verb, v))
		}
		for _, out := range outs {
			for _, m := range marks {
				if strings.Contains(out, m) {
					t.Fatalf("formatting %T printed the detector key: %s", v, out)
				}
			}
		}
	}
}

// A refused request keeps its nonce, so the lease can check the nonce before
// it answers the refusal.
func TestRefusedRequestKeepsItsNonce(t *testing.T) {
	got, err := readOne(`{"id":2,"nonce":"n1","op":"apply","apply":{"service":"sim","on":true,"chainId":1}}` + "\n")
	if refusalCode(err) != codeBadSettings || got != (request{ID: 2, Nonce: "n1"}) {
		t.Fatalf("got %+v, %v; want only ID 2, the nonce and bad_settings", got, err)
	}
	got, err = readOne(`{"id":3,"nonce":"n1","op":"status","pid":1}` + "\n")
	if refusalCode(err) != codeBadRequest || got != (request{}) {
		t.Fatalf("an undecoded request: %+v, %v; want nothing kept", got, err)
	}
	got, err = readOne(`{"id":4,"nonce":"n1","op":"status"}` + "\n")
	if err != nil || got != (request{ID: 4, Nonce: "n1", Op: opStatus}) {
		t.Fatalf("got %+v, %v", got, err)
	}
}
