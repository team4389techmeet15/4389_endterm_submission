package main

import (
	"bytes"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/x402"
)

// The facilitator signs redeemDelegations itself for live Sepolia. The test key is
// synthetic, derived at runtime from a fixed seed.
func TestSendSignedBuildsAnEIP1559Redeem(t *testing.T) {
	key, err := crypto.ToECDSA(crypto.Keccak256([]byte("x402demo synthetic facilitator")))
	if err != nil {
		t.Fatal(err)
	}
	var sent *types.Transaction
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var q struct {
			Method string
			Params []any
		}
		_ = json.Unmarshal(raw, &q)
		out := map[string]any{"jsonrpc": "2.0", "id": 1}
		switch q.Method {
		case "eth_getTransactionCount":
			out["result"] = "0x7"
		case "eth_maxPriorityFeePerGas":
			out["result"] = "0x3b9aca00"
		case "eth_getBlockByNumber":
			out["result"] = map[string]string{"baseFeePerGas": "0x10"}
		case "eth_sendRawTransaction":
			b, _ := hexutil.Decode(q.Params[0].(string))
			sent = new(types.Transaction)
			if err := sent.UnmarshalBinary(b); err != nil {
				t.Errorf("raw tx: %v", err)
			}
			out["result"] = sent.Hash().Hex()
		default:
			out["error"] = map[string]any{"code": -32601, "message": "no"}
		}
		_ = json.NewEncoder(w).Encode(out)
	}))
	defer srv.Close()

	fac := core.Address(crypto.PubkeyToAddress(key.PublicKey))
	g := &gateway{chainID: core.Sepolia, facilitator: fac, rpcURL: srv.URL, key: key}
	data := []byte{0xca, 0xfe, 0xba, 0xbe}
	hash, err := g.sendSigned(data)
	if err != nil {
		t.Fatal(err)
	}
	if sent == nil || hash != sent.Hash().Hex() {
		t.Fatalf("no transaction sent (hash %s)", hash)
	}
	from, err := types.Sender(types.LatestSignerForChainID(sent.ChainId()), sent)
	if err != nil || core.Address(from) != fac {
		t.Fatalf("signer %s, %v", from.Hex(), err)
	}
	dm := registry.FrameworkAddress(registry.DelegationManager)
	if sent.ChainId().Uint64() != uint64(core.Sepolia) || sent.Nonce() != 7 || sent.Gas() != 500000 ||
		core.Address(*sent.To()) != dm || !strings.EqualFold(hexutil.Encode(sent.Data()), "0xcafebabe") ||
		sent.GasTipCap().Cmp(big.NewInt(1e9)) != 0 || sent.GasFeeCap().Cmp(big.NewInt(1e9+32)) != 0 || sent.Value().Sign() != 0 {
		t.Fatalf("transaction: chain %v nonce %d gas %d to %v tip %v cap %v", sent.ChainId(), sent.Nonce(), sent.Gas(), sent.To(), sent.GasTipCap(), sent.GasFeeCap())
	}
}

// With -remote, the seller lists the facilitator addresses from /supported and has the
// facilitator verify and settle each payment with the x402 v2 request body. The fake
// facilitator answers like MetaMask's (supported list checked 2026-12-01). Keys are
// synthetic, derived at runtime from fixed seeds.
func TestRemoteFacilitatorSettlesAPaidSearch(t *testing.T) {
	chainID := core.BaseSepolia
	reg, err := registry.Load(chainID)
	if err != nil {
		t.Fatal(err)
	}
	usdc, _ := reg.BySymbol("USDC")
	facs := []string{"0xC066ac5D385419B1A8c43A0E146fA439837a8B8c", "0xB01caEa8c6C47bbf4F4b4c5080Ca642043359C2E", "0xB42F812A44c22cc6b861478900401ee759EbEAD6"}
	tx := "0x" + strings.Repeat("ab", 32)
	var refuse atomic.Bool
	var calls atomic.Int32
	var gotBody atomic.Value
	fac := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/x402/supported":
			_ = json.NewEncoder(w).Encode(map[string]any{"kinds": []any{
				map[string]any{"x402Version": 2, "scheme": "exact", "network": "eip155:1", "extra": map[string]any{"assetTransferMethods": []string{"erc7710"}, "facilitatorAddresses": []string{facs[0]}}},
				map[string]any{"x402Version": 2, "scheme": "exact", "network": "eip155:84532", "extra": map[string]any{"assetTransferMethods": []string{"eip3009", "permit2", "erc7710"}, "facilitatorAddresses": facs}},
			}})
		case "/x402/verify":
			calls.Add(1)
			raw, _ := io.ReadAll(r.Body)
			gotBody.Store(raw)
			if refuse.Load() {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"isValid":false,"invalidReason":"insufficient_funds"}`)
				return
			}
			_, _ = io.WriteString(w, `{"isValid":true}`)
		case "/x402/settle":
			calls.Add(1)
			_, _ = io.WriteString(w, `{"success":true,"transaction":"`+tx+`","network":"eip155:84532"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer fac.Close()
	payTo := core.Address{0x50, 0x03}
	g, err := newGateway(chainID, "USDC", payTo.Checksum(), "", 10000, "", "http://127.0.0.1:1", "http://127.0.0.1:4020", fac.URL+"/x402/")
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(g)
	defer srv.Close()

	// Unpaid: 402 with the facilitators from /supported for this network.
	resp, err := http.Get(srv.URL + "/search?q=fees&format=json")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	pr, err := x402.DecodeRequired(resp.Header.Get(egress.HeaderPaymentRequired))
	if err != nil || resp.StatusCode != http.StatusPaymentRequired || pr.Resource.URL != "http://127.0.0.1:4020/search" {
		t.Fatalf("unpaid: status %d, %+v, %v", resp.StatusCode, pr, err)
	}
	offer, err := x402.Select(pr, chainID, reg)
	if err != nil || offer.FacilitatorList() != facs[1]+","+facs[2]+","+facs[0] {
		t.Fatalf("offer facilitators = %s, %v", offer.FacilitatorList(), err)
	}

	header := signedPayment(t, offer, usdc.Address)
	paid := func() *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/search?q=fees&format=json", nil)
		req.Header.Set(egress.HeaderPaymentSignature, header)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	resp = paid()
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	settled, err := x402.DecodeSettlement(resp.Header.Get(egress.HeaderPaymentResponse))
	if resp.StatusCode != http.StatusOK || string(body) != demoSearchResults || err != nil || !settled.Success || settled.Transaction != tx || calls.Load() != 2 {
		t.Fatalf("paid: status %d body %s settlement %+v %v, %d calls", resp.StatusCode, body, settled, err, calls.Load())
	}
	// The facilitator gets the decoded payment and the exact requirement it accepted.
	var sent struct {
		Version      int             `json:"x402Version"`
		Payload      json.RawMessage `json:"paymentPayload"`
		Requirements json.RawMessage `json:"paymentRequirements"`
	}
	if err := json.Unmarshal(gotBody.Load().([]byte), &sent); err != nil || sent.Version != 2 || !bytes.Equal(sent.Requirements, offer.Raw) ||
		!strings.Contains(string(sent.Payload), `"permissionContext":"0x`) {
		t.Fatalf("verify body = %s, %v", gotBody.Load(), err)
	}

	// A refusal comes back as 402, and nothing is settled.
	refuse.Store(true)
	before := calls.Load()
	resp = paid()
	resp.Body.Close()
	if resp.StatusCode != http.StatusPaymentRequired || calls.Load() != before+1 {
		t.Fatalf("refused: status %d, %d calls", resp.StatusCode, calls.Load()-before)
	}
}

// signedPayment builds a PAYMENT-SIGNATURE for offer: an owner's x402 budget delegation to
// a session key, and the session key's open redelegation of the offer's payment.
func signedPayment(t *testing.T, offer x402.Offer, token core.Address) string {
	t.Helper()
	ownerKey, _ := crypto.ToECDSA(crypto.Keccak256([]byte("x402demo synthetic owner")))
	sessionKey, _ := crypto.ToECDSA(crypto.Keccak256([]byte("x402demo synthetic session")))
	owner := core.Address(crypto.PubkeyToAddress(ownerKey.PublicKey))
	sign := func(d build.Delegation, key []byte) []byte {
		k, _ := crypto.ToECDSA(key)
		digest := d.SigningHash(offer.ChainID)
		sig, err := crypto.Sign(digest[:], k)
		if err != nil {
			t.Fatal(err)
		}
		sig[64] += 27
		return sig
	}
	now := uint64(time.Now().Unix())
	nonce, salt := core.ZeroUnits(), core.UnitsFromUint64(1)
	g := build.Grant{Owner: owner, Session: core.Address(crypto.PubkeyToAddress(sessionKey.PublicKey)), Token: token, X402: true,
		Start: now - 10, Expiry: now + 3600, PeriodSeconds: 3600, PeriodAmount: core.UnitsFromUint64(1_000_000), Nonce: &nonce, Salt: &salt}
	root, err := g.Delegation()
	if err != nil {
		t.Fatal(err)
	}
	root.Signature = sign(root, crypto.FromECDSA(ownerKey))
	leaf, err := build.X402Payment{Grant: g, Root: root, Facilitators: offer.Facilitators, PayTo: offer.PayTo,
		Amount: offer.Amount, Expiry: now + 60, Salt: core.UnitsFromUint64(7)}.Redelegation()
	if err != nil {
		t.Fatal(err)
	}
	leaf.Signature = sign(leaf, crypto.FromECDSA(sessionKey))
	pc, err := build.PermissionContextChain(leaf, root)
	if err != nil {
		t.Fatal(err)
	}
	header, err := x402.EncodePayment(offer, owner, pc)
	if err != nil {
		t.Fatal(err)
	}
	return header
}
