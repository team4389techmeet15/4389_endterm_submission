//go:build record

// TestRecordFrameworkCode reads the runtime code of every Delegation Framework contract
// from the chain at AL_RECORD_SOURCE_URL and checks it with MatchesFrameworkCode, the
// check that x402 budgets pass before each payment. The endpoint is never printed.
//
//	AL_RECORD_SOURCE_URL=<rpc> go test -tags record -run TestRecordFrameworkCode -v ./internal/chain/registry/

package registry

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"testing"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/core"
)

func TestRecordFrameworkCode(t *testing.T) {
	source := os.Getenv("AL_RECORD_SOURCE_URL")
	if source == "" {
		t.Fatalf("AL_RECORD_SOURCE_URL is not set")
	}
	call := func(method string, params ...any) string {
		t.Helper()
		body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		resp, err := http.Post(source, "application/json", bytes.NewReader(body))
		if err != nil {
			t.Fatalf("%s: request failed", method)
		}
		defer resp.Body.Close()
		var out struct {
			Result string
			Error  *struct{ Message string }
		}
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil || out.Error != nil {
			t.Fatalf("%s: bad response", method)
		}
		return out.Result
	}
	chainID, err := core.ParseChainIDHex(call("eth_chainId"))
	if err != nil || !chainID.IsAllowed() {
		t.Fatalf("chain %v is not supported: %v", chainID, err)
	}
	t.Logf("chain %d at block %s", chainID, call("eth_blockNumber"))
	for _, c := range Framework() {
		code, err := hexutil.Decode(call("eth_getCode", c.Address.Checksum(), "latest"))
		if err != nil {
			t.Fatalf("%s: bad code", c.Name)
		}
		ok := MatchesFrameworkCode(chainID, c.Address, code)
		t.Logf("%-34s %s code hash %s match %v", c.Name, c.Address.Checksum(), crypto.Keccak256Hash(code).Hex(), ok)
		if !ok {
			t.Errorf("%s does not match the pinned v1.3.0 runtime", c.Name)
		}
	}
}
