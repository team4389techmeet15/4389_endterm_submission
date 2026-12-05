// Command x402demo is a loopback x402 seller for tests and demonstrations only (DA-51).
// It is not part of the app and is never shipped. It charges one x402 `exact` erc7710
// payment per request on two routes: GET /search returns a fixed search result in the
// SearXNG JSON format, and POST .../chat/completions is passed to an OpenAI-compatible
// model server (for example llama-server).
//
// Settlement sends DelegationManager.redeemDelegations. Three ways to run it:
//
// Local Anvil fork: the facilitator is an unlocked Anvil account (eth_sendTransaction).
//
//	anvil --fork-url "$SEPOLIA_RPC" --block-time 12
//	go run ./testdata/x402demo -rpc http://127.0.0.1:8545 -upstream http://127.0.0.1:8080 \
//	  -payto 0x... -facilitator <an Anvil default account>
//
// Live Sepolia: the facilitator signs its own transactions with a test key read from the
// environment (never a flag, never logged, never committed). Fund its address with a
// little Sepolia ETH for gas.
//
//	AL_X402_FACILITATOR_KEY=<hex test key> go run ./testdata/x402demo \
//	  -rpc "$SEPOLIA_RPC" -upstream http://127.0.0.1:8080 -payto 0x...
//
// A remote facilitator, such as MetaMask's on Base Sepolia: the seller reads the
// facilitator's addresses from its /supported list, publishes them as
// extra.facilitatorAddresses, and has it verify and settle each payment. No key and no
// RPC are needed.
//
//	go run ./testdata/x402demo -chain 84532 -payto 0x... \
//	  -remote https://tx-sentinel-base-sepolia.api.cx.metamask.io/platform/v2/x402
//
// Then, in the app, set the web search address to http://127.0.0.1:4020, or add
// http://127.0.0.1:4020/v1 as a model, create an x402 budget in Grants, and search or
// chat. Each search or reply settles one payment.
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"time"

	"crypto/ecdsa"
	"math/big"
	"os"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/x402"
)

type gateway struct {
	chainID     core.ChainID
	reg         registry.Registry
	token       registry.Token
	payTo       core.Address
	facilitator core.Address // the local account that settles; unused with remote
	// facilitators are the addresses offers list, ascending.
	facilitators []core.Address
	// remote is the base URL of a remote facilitator that settles, or "".
	remote   string
	amount   core.Units
	rpcURL   string
	upstream *httputil.ReverseProxy
	self     string
	// key signs settlements locally (live Sepolia); nil uses eth_sendTransaction (Anvil).
	key *ecdsa.PrivateKey
}

// demoSearchResults is the fixed body of a paid GET /search.
const demoSearchResults = `{"results":[{"title":"x402 demo result","url":"https://example.com/x402-demo","content":"This search result was paid for with x402."}]}`

func main() {
	listen := flag.String("listen", "127.0.0.1:4020", "loopback address to serve on")
	upstreamURL := flag.String("upstream", "http://127.0.0.1:8080", "OpenAI-compatible model server")
	rpcURL := flag.String("rpc", "http://127.0.0.1:8545", "Sepolia JSON-RPC, or local Anvil with unlocked accounts")
	chain := flag.Uint64("chain", uint64(core.Sepolia), "chain ID the payments use")
	symbol := flag.String("token", "USDC", "listed token symbol to charge")
	payTo := flag.String("payto", "", "address that receives payments")
	fac := flag.String("facilitator", "", "unlocked Anvil account that redeems payments (not needed with AL_X402_FACILITATOR_KEY)")
	amount := flag.Uint64("amount", 10000, "price per request in token units (10000 = 0.01 USDC)")
	remote := flag.String("remote", "", "base URL of a remote x402 facilitator that settles instead of a local account")
	flag.Parse()

	if !strings.HasPrefix(*listen, "127.0.0.1:") {
		log.Fatal("x402demo serves on 127.0.0.1 only")
	}
	var key *ecdsa.PrivateKey
	if raw := strings.TrimPrefix(strings.TrimSpace(os.Getenv("AL_X402_FACILITATOR_KEY")), "0x"); raw != "" && *remote == "" {
		k, err := crypto.HexToECDSA(raw)
		if err != nil {
			log.Fatal("AL_X402_FACILITATOR_KEY is not a hex secp256k1 key")
		}
		key = k
		addr := core.Address(crypto.PubkeyToAddress(k.PublicKey))
		if *fac != "" && !strings.EqualFold(*fac, addr.Hex()) {
			log.Fatal("-facilitator does not match AL_X402_FACILITATOR_KEY")
		}
		*fac = addr.Checksum()
		log.Printf("x402demo: facilitator %s signs settlements locally", *fac)
	}
	g, err := newGateway(core.ChainID(*chain), *symbol, *payTo, *fac, *amount, *rpcURL, *upstreamURL, "http://"+*listen, *remote)
	if err != nil {
		log.Fatal(err)
	}
	g.key = key
	log.Printf("x402demo: charging %s %s per request to %s on chain %d; facilitators %v", g.amount.FormatDecimals(g.token.Decimals), g.token.Symbol, g.payTo.Checksum(), g.chainID, g.facilitators)
	srv := &http.Server{Addr: *listen, Handler: g, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}

func newGateway(chainID core.ChainID, symbol, payTo, fac string, amount uint64, rpcURL, upstreamURL, self, remote string) (*gateway, error) {
	reg, err := registry.Load(chainID)
	if err != nil {
		return nil, err
	}
	tok, ok := reg.BySymbol(symbol)
	if !ok || tok.IsNative() {
		return nil, fmt.Errorf("token %q is not a listed ERC-20 on chain %d", symbol, chainID)
	}
	to, err := core.ParseAddress(payTo)
	if err != nil {
		return nil, fmt.Errorf("-payto: %w", err)
	}
	var f core.Address
	var facs []core.Address
	if remote != "" {
		remote = strings.TrimRight(remote, "/")
		if facs, err = supportedFacilitators(remote, chainID); err != nil {
			return nil, err
		}
	} else {
		if f, err = core.ParseAddress(fac); err != nil {
			return nil, fmt.Errorf("-facilitator: %w", err)
		}
		facs = []core.Address{f}
	}
	slices.SortFunc(facs, func(a, b core.Address) int { return bytes.Compare(a[:], b[:]) })
	up, err := url.Parse(upstreamURL)
	if err != nil {
		return nil, err
	}
	return &gateway{chainID: chainID, reg: reg, token: tok, payTo: to, facilitator: f, facilitators: slices.Compact(facs),
		remote: remote, amount: core.UnitsFromUint64(amount), rpcURL: rpcURL,
		upstream: httputil.NewSingleHostReverseProxy(up), self: self}, nil
}

// required returns the PAYMENT-REQUIRED header for the resource at path.
func (g *gateway) required(path string) (string, error) {
	req, err := x402.Requirement(g.chainID, g.token.Address, g.payTo, g.facilitators, g.amount, 60)
	if err != nil {
		return "", err
	}
	return x402.EncodeRequired(x402.PaymentRequired{
		Version: x402.Version, Error: "PAYMENT-SIGNATURE header is required",
		Resource: &x402.Resource{URL: g.self + path, Description: "One paid request", MimeType: "application/json"},
		Accepts:  []json.RawMessage{req},
	})
}

// supportedFacilitators reads the facilitator addresses that a remote facilitator lists
// for erc7710 payments on chainID (GET <remote>/supported, x402 v2).
func supportedFacilitators(remote string, chainID core.ChainID) ([]core.Address, error) {
	var supported struct {
		Kinds []struct {
			Version int    `json:"x402Version"`
			Scheme  string `json:"scheme"`
			Network string `json:"network"`
			Extra   struct {
				Methods      []string `json:"assetTransferMethods"`
				Facilitators []string `json:"facilitatorAddresses"`
			} `json:"extra"`
		} `json:"kinds"`
	}
	if err := remoteCall(http.MethodGet, remote+"/supported", nil, &supported); err != nil {
		return nil, err
	}
	for _, k := range supported.Kinds {
		if k.Version != x402.Version || k.Scheme != x402.SchemeExact || k.Network != x402.Network(chainID) || !slices.Contains(k.Extra.Methods, x402.MethodERC7710) {
			continue
		}
		var out []core.Address
		for _, s := range k.Extra.Facilitators {
			a, err := core.ParseAddress(s)
			if err != nil {
				return nil, fmt.Errorf("remote facilitator lists a bad address %q", s)
			}
			out = append(out, a)
		}
		if len(out) == 0 || len(out) > build.MaxX402Facilitators {
			return nil, fmt.Errorf("remote facilitator lists %d addresses for %s", len(out), x402.Network(chainID))
		}
		return out, nil
	}
	return nil, fmt.Errorf("remote facilitator does not list erc7710 payments on %s", x402.Network(chainID))
}

// remoteCall sends one JSON request to the remote facilitator and decodes its JSON answer.
// A refusal comes back as a non-2xx status with an isValid or success body, which is
// decoded like an answer.
func remoteCall(method, target string, body, out any) error {
	var in io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		in = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, target, in)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Timeout: 90 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return err
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("%s: status %d", target, resp.StatusCode)
	}
	return nil
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	search := r.Method == http.MethodGet && r.URL.Path == "/search"
	if !search && (r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions")) {
		g.upstream.ServeHTTP(w, r) // model listing and probes are free
		return
	}
	sig := r.Header.Get(egress.HeaderPaymentSignature)
	if sig == "" {
		g.paymentRequired(w, r.URL.Path, "")
		return
	}
	tx, err := g.settle(sig)
	if err != nil {
		log.Printf("x402demo: payment refused: %v", err)
		g.paymentRequired(w, r.URL.Path, err.Error())
		return
	}
	log.Printf("x402demo: settled %s", tx)
	resp, _ := x402.EncodeSettlement(x402.Settlement{Success: true, Transaction: tx, Network: x402.Network(g.chainID)})
	w.Header().Set(egress.HeaderPaymentResponse, resp)
	if search {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, demoSearchResults)
		return
	}
	r.Header.Del(egress.HeaderPaymentSignature)
	g.upstream.ServeHTTP(w, r)
}

func (g *gateway) paymentRequired(w http.ResponseWriter, path, reason string) {
	required, err := g.required(path)
	if err != nil {
		http.Error(w, "x402demo: cannot build the payment requirement", http.StatusInternalServerError)
		return
	}
	w.Header().Set(egress.HeaderPaymentRequired, required)
	if reason != "" {
		resp, _ := x402.EncodeSettlement(x402.Settlement{Success: false, ErrorReason: "invalid_payment", Network: x402.Network(g.chainID)})
		w.Header().Set(egress.HeaderPaymentResponse, resp)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusPaymentRequired)
	_, _ = w.Write([]byte("{}"))
}

// settle verifies the payment offline. A remote facilitator then verifies and settles it;
// otherwise the gateway simulates redeemDelegations, sends it from the local facilitator
// account and waits for the receipt.
func (g *gateway) settle(sig string) (string, error) {
	p, err := x402.DecodePayment(sig, g.chainID, g.reg)
	if err != nil {
		return "", err
	}
	o := p.Offer
	if o.Token.Address != g.token.Address || o.PayTo != g.payTo || !slices.Equal(o.Facilitators, g.facilitators) || o.Amount != g.amount {
		return "", errors.New("payment does not match the offer")
	}
	if _, err := x402.VerifyPayment(p); err != nil {
		return "", err
	}
	if g.remote != "" {
		return g.remoteSettle(sig, o.Raw)
	}
	exec := build.X402Payment{Grant: build.Grant{Token: o.Token.Address}, PayTo: o.PayTo, Amount: o.Amount}.X402Execution()
	data, err := build.RedeemX402(g.chainID, g.facilitator, p.PermissionContext, exec)
	if err != nil {
		return "", err
	}
	call := map[string]string{
		"from": g.facilitator.Hex(), "to": registry.FrameworkAddress(registry.DelegationManager).Hex(),
		"data": fmt.Sprintf("0x%x", data),
	}
	if _, err := g.rpc("eth_estimateGas", call); err != nil {
		return "", fmt.Errorf("simulation failed: %w", err)
	}
	call["gas"] = "0x7a120" // 500000: an explicit limit, as the scheme recommends
	var hash string
	if g.key != nil {
		if hash, err = g.sendSigned(data); err != nil {
			return "", err
		}
	} else {
		raw, err := g.rpc("eth_sendTransaction", call)
		if err != nil {
			return "", err
		}
		if err := json.Unmarshal(raw, &hash); err != nil {
			return "", err
		}
	}
	// Sepolia blocks come every 12 seconds; wait up to 90.
	for i := 0; i < 180; i++ {
		raw, err := g.rpc("eth_getTransactionReceipt", hash)
		if err == nil && string(raw) != "null" {
			var rc struct{ Status string }
			if err := json.Unmarshal(raw, &rc); err != nil {
				return "", err
			}
			if rc.Status != "0x1" {
				return "", errors.New("redeemDelegations reverted")
			}
			return hash, nil
		}
		time.Sleep(500 * time.Millisecond)
	}
	return "", errors.New("no receipt")
}

// remoteSettle has the remote facilitator verify, then settle, the payment in sig against
// the requirement it accepted (POST /verify and /settle, x402 v2).
func (g *gateway) remoteSettle(sig string, accepted json.RawMessage) (string, error) {
	payload, err := base64.StdEncoding.DecodeString(sig)
	if err != nil {
		if payload, err = base64.RawStdEncoding.DecodeString(sig); err != nil {
			return "", err
		}
	}
	body := map[string]any{"x402Version": x402.Version, "paymentPayload": json.RawMessage(payload), "paymentRequirements": accepted}
	var verified struct {
		IsValid        bool   `json:"isValid"`
		InvalidReason  string `json:"invalidReason"`
		InvalidMessage string `json:"invalidMessage"`
	}
	if err := remoteCall(http.MethodPost, g.remote+"/verify", body, &verified); err != nil {
		return "", err
	}
	if !verified.IsValid {
		return "", fmt.Errorf("remote facilitator refused the payment: %s %s", verified.InvalidReason, verified.InvalidMessage)
	}
	var settled struct {
		Success     bool   `json:"success"`
		ErrorReason string `json:"errorReason"`
		Transaction string `json:"transaction"`
	}
	if err := remoteCall(http.MethodPost, g.remote+"/settle", body, &settled); err != nil {
		return "", err
	}
	if !settled.Success {
		return "", fmt.Errorf("remote facilitator did not settle: %s", settled.ErrorReason)
	}
	return settled.Transaction, nil
}

// sendSigned signs redeemDelegations as an EIP-1559 transaction with the facilitator key
// and broadcasts it.
func (g *gateway) sendSigned(data []byte) (string, error) {
	quantity := func(method string, params ...any) (*big.Int, error) {
		raw, err := g.rpc(method, params...)
		if err != nil {
			return nil, err
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return nil, err
		}
		v, ok := new(big.Int).SetString(strings.TrimPrefix(s, "0x"), 16)
		if !ok {
			return nil, fmt.Errorf("%s: bad quantity", method)
		}
		return v, nil
	}
	nonce, err := quantity("eth_getTransactionCount", g.facilitator.Hex(), "pending")
	if err != nil {
		return "", err
	}
	tip, err := quantity("eth_maxPriorityFeePerGas")
	if err != nil {
		return "", err
	}
	raw, err := g.rpc("eth_getBlockByNumber", "latest", false)
	if err != nil {
		return "", err
	}
	var head struct {
		BaseFeePerGas string `json:"baseFeePerGas"`
	}
	if err := json.Unmarshal(raw, &head); err != nil {
		return "", err
	}
	base, ok := new(big.Int).SetString(strings.TrimPrefix(head.BaseFeePerGas, "0x"), 16)
	if !ok {
		return "", errors.New("latest block has no base fee")
	}
	to := common.Address(registry.FrameworkAddress(registry.DelegationManager))
	tx := types.NewTx(&types.DynamicFeeTx{
		ChainID: new(big.Int).SetUint64(uint64(g.chainID)), Nonce: nonce.Uint64(),
		GasTipCap: tip, GasFeeCap: new(big.Int).Add(new(big.Int).Mul(base, big.NewInt(2)), tip),
		Gas: 500000, To: &to, Data: data,
	})
	signed, err := types.SignTx(tx, types.LatestSignerForChainID(tx.ChainId()), g.key)
	if err != nil {
		return "", err
	}
	bin, err := signed.MarshalBinary()
	if err != nil {
		return "", err
	}
	raw, err = g.rpc("eth_sendRawTransaction", fmt.Sprintf("0x%x", bin))
	if err != nil {
		return "", err
	}
	var hash string
	if err := json.Unmarshal(raw, &hash); err != nil {
		return "", err
	}
	return hash, nil
}

func (g *gateway) rpc(method string, params ...any) (json.RawMessage, error) {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	resp, err := http.Post(g.rpcURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	var out struct {
		Result json.RawMessage
		Error  *struct{ Message string }
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	if out.Error != nil {
		return nil, errors.New(out.Error.Message)
	}
	return out.Result, nil
}
