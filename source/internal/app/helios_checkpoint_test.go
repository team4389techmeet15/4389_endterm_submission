package app

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"

	"accesslayer/internal/chain/rpc"
)

const finalizedHeaderFixture = `{
  "execution_optimistic": false,
  "finalized": true,
  "data": {
    "root": "0x7d3c1f0e2b4a69885746352413021f0e0d0c0b0a09080706050403020100fedc",
    "canonical": true,
    "header": {
      "message": {
        "slot": "9123456",
        "proposer_index": "1234",
        "parent_root": "0x1111111111111111111111111111111111111111111111111111111111111111",
        "state_root": "0x2222222222222222222222222222222222222222222222222222222222222222",
        "body_root": "0x3333333333333333333333333333333333333333333333333333333333333333"
      },
      "signature": "0x44"
    }
  }
}`

func TestParseFinalizedHeader(t *testing.T) {
	root, slot, err := parseFinalizedHeader([]byte(finalizedHeaderFixture))
	if err != nil {
		t.Fatalf("parseFinalizedHeader: %v", err)
	}
	if got := "0x" + hex.EncodeToString(root[:]); got != "0x7d3c1f0e2b4a69885746352413021f0e0d0c0b0a09080706050403020100fedc" {
		t.Fatalf("root = %s", got)
	}
	if slot != 9123456 {
		t.Fatalf("slot = %d, want 9123456", slot)
	}

	goodRoot := `"0x` + strings.Repeat("ab", 32) + `"`
	for name, body := range map[string]string{
		"not JSON":       `{`,
		"no data":        `{}`,
		"no root":        `{"data":{"header":{"message":{"slot":"1"}}}}`,
		"short root":     `{"data":{"root":"0xabcd","header":{"message":{"slot":"1"}}}}`,
		"root no 0x":     `{"data":{"root":"` + strings.Repeat("ab", 32) + `","header":{"message":{"slot":"1"}}}}`,
		"root not hex":   `{"data":{"root":"0x` + strings.Repeat("zz", 32) + `","header":{"message":{"slot":"1"}}}}`,
		"zero root":      `{"data":{"root":"0x` + strings.Repeat("00", 32) + `","header":{"message":{"slot":"1"}}}}`,
		"no slot":        `{"data":{"root":` + goodRoot + `,"header":{"message":{}}}}`,
		"empty slot":     `{"data":{"root":` + goodRoot + `,"header":{"message":{"slot":""}}}}`,
		"numeric slot":   `{"data":{"root":` + goodRoot + `,"header":{"message":{"slot":1}}}}`,
		"negative slot":  `{"data":{"root":` + goodRoot + `,"header":{"message":{"slot":"-1"}}}}`,
		"signed slot":    `{"data":{"root":` + goodRoot + `,"header":{"message":{"slot":"+1"}}}}`,
		"slot overflows": `{"data":{"root":` + goodRoot + `,"header":{"message":{"slot":"18446744073709551616"}}}}`,
	} {
		if _, _, err := parseFinalizedHeader([]byte(body)); err == nil {
			t.Errorf("%s: parseFinalizedHeader accepted %s", name, body)
		}
	}
}

type checkpointReply struct {
	result string // JSON result, used when err is nil
	err    error
}

// fakeBeaconRoots answers eth_call with scripted replies; the last reply repeats.
type fakeBeaconRoots struct {
	replies []checkpointReply
	calls   []string // JSON of each call's method and params
}

func (f *fakeBeaconRoots) Call(_ context.Context, method string, args ...any) (json.RawMessage, error) {
	params, err := json.Marshal(args)
	if err != nil {
		return nil, err
	}
	f.calls = append(f.calls, method+" "+string(params))
	r := f.replies[min(len(f.calls), len(f.replies))-1]
	if r.err != nil {
		return nil, r.err
	}
	return json.RawMessage(r.result), nil
}

// wantBeaconRootsCall is the eth_call for the block at slot s on Sepolia.
func wantBeaconRootsCall(s uint64) string {
	var ts [32]byte
	binary.BigEndian.PutUint64(ts[24:], 1655733600+s*12)
	return fmt.Sprintf(`eth_call [{"data":"0x%s","to":"0x000f3df6d732807ef1319fb7b8bb8522d0beac02"},"latest"]`, hex.EncodeToString(ts[:]))
}

var (
	testCheckpointRoot = [32]byte{0x7d, 0x3c, 0x1f, 31: 0xdc}
	testCheckpointHex  = `"0x` + hex.EncodeToString(testCheckpointRoot[:]) + `"`
	revertReply        = checkpointReply{err: &rpc.RemoteError{Code: 3}}
)

const testCheckpointSlot uint64 = 9123456

func TestVerifyCheckpointMatch(t *testing.T) {
	f := &fakeBeaconRoots{replies: []checkpointReply{{result: testCheckpointHex}}}
	if err := verifyCheckpoint(context.Background(), f, testCheckpointRoot, testCheckpointSlot); err != nil {
		t.Fatalf("verifyCheckpoint: %v", err)
	}
	if len(f.calls) != 1 || f.calls[0] != wantBeaconRootsCall(testCheckpointSlot+1) {
		t.Fatalf("calls = %q, want [%q]", f.calls, wantBeaconRootsCall(testCheckpointSlot+1))
	}
}

// Only a well-formed root that differs is a disagreement, which keeps Helios off until the
// server or the network changes.
func TestVerifyCheckpointMismatch(t *testing.T) {
	for name, result := range map[string]string{
		"other root": `"0x` + strings.Repeat("ee", 32) + `"`,
		"zero root":  `"0x` + strings.Repeat("00", 32) + `"`,
	} {
		f := &fakeBeaconRoots{replies: []checkpointReply{{result: result}}}
		err := verifyCheckpoint(context.Background(), f, testCheckpointRoot, testCheckpointSlot)
		if !errors.Is(err, ErrCheckpointMismatch) {
			t.Errorf("%s: err = %v, want ErrCheckpointMismatch", name, err)
		}
		if len(f.calls) != 1 {
			t.Errorf("%s: %d calls, want 1", name, len(f.calls))
		}
	}
}

// A provider can answer an empty slot with "0x" instead of a revert. An answer that is not a
// 32-byte root proves nothing, so the check is unverified and tries again later.
func TestVerifyCheckpointMalformedAnswerIsUnverified(t *testing.T) {
	for name, result := range map[string]string{
		"empty":        `"0x"`,
		"short":        `"0x7d3c"`,
		"long":         `"0x` + hex.EncodeToString(testCheckpointRoot[:]) + `00"`,
		"not hex":      `"0x` + strings.Repeat("zz", 32) + `"`,
		"not a string": `{"root":` + testCheckpointHex + `}`,
		"null":         `null`,
	} {
		f := &fakeBeaconRoots{replies: []checkpointReply{{result: result}}}
		err := verifyCheckpoint(context.Background(), f, testCheckpointRoot, testCheckpointSlot)
		if !errors.Is(err, ErrCheckpointUnverified) || errors.Is(err, ErrCheckpointMismatch) {
			t.Errorf("%s: err = %v, want ErrCheckpointUnverified", name, err)
		}
		if len(f.calls) != 1 {
			t.Errorf("%s: %d calls, want 1", name, len(f.calls))
		}
	}
}

func TestVerifyCheckpointSkipsMissedSlots(t *testing.T) {
	f := &fakeBeaconRoots{replies: []checkpointReply{revertReply, {result: testCheckpointHex}}}
	if err := verifyCheckpoint(context.Background(), f, testCheckpointRoot, testCheckpointSlot); err != nil {
		t.Fatalf("verifyCheckpoint: %v", err)
	}
	if len(f.calls) != 2 {
		t.Fatalf("calls = %d, want 2", len(f.calls))
	}
	if f.calls[1] != wantBeaconRootsCall(testCheckpointSlot+2) {
		t.Fatalf("second call = %s, want %s", f.calls[1], wantBeaconRootsCall(testCheckpointSlot+2))
	}
}

func TestVerifyCheckpointGivesUpAfter32(t *testing.T) {
	f := &fakeBeaconRoots{replies: []checkpointReply{revertReply}}
	err := verifyCheckpoint(context.Background(), f, testCheckpointRoot, testCheckpointSlot)
	if !errors.Is(err, ErrCheckpointUnverified) || errors.Is(err, ErrCheckpointMismatch) {
		t.Fatalf("err = %v, want ErrCheckpointUnverified", err)
	}
	if len(f.calls) != 32 || f.calls[31] != wantBeaconRootsCall(testCheckpointSlot+32) {
		t.Fatalf("%d calls, last %q; want 32 ending at slot+32", len(f.calls), f.calls[len(f.calls)-1])
	}
}

func TestVerifyCheckpointStopsOnReadFailure(t *testing.T) {
	// Only a revert (code 3) means an empty slot. Any other failure stops the
	// check, so a network problem never reads as a missed slot or a mismatch.
	for name, cause := range map[string]error{
		"transport":    rpc.ErrUnavailable,
		"rate limited": &rpc.HTTPStatusError{StatusCode: 429},
		"server error": &rpc.RemoteError{Code: -32000},
	} {
		f := &fakeBeaconRoots{replies: []checkpointReply{{err: cause}, {result: testCheckpointHex}}}
		err := verifyCheckpoint(context.Background(), f, testCheckpointRoot, testCheckpointSlot)
		if !errors.Is(err, ErrCheckpointUnverified) || !errors.Is(err, cause) {
			t.Errorf("%s: err = %v, want ErrCheckpointUnverified wrapping the cause", name, err)
		}
		if len(f.calls) != 1 {
			t.Errorf("%s: %d calls, want 1", name, len(f.calls))
		}
	}

	f := &fakeBeaconRoots{replies: []checkpointReply{{result: testCheckpointHex}}}
	if err := verifyCheckpoint(context.Background(), f, testCheckpointRoot, math.MaxUint64-10); !errors.Is(err, ErrCheckpointUnverified) || len(f.calls) != 0 {
		t.Fatalf("slot near the uint64 limit: err = %v after %d calls, want ErrCheckpointUnverified and no call", err, len(f.calls))
	}
}
