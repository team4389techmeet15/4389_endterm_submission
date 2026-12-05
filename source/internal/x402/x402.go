// Package x402 implements the client side of the x402 v2 `exact` EVM scheme with the
// `erc7710` asset transfer method (DA-51): it decodes PAYMENT-REQUIRED, selects a
// requirement the app can pay, builds the PAYMENT-SIGNATURE payload around a signed
// MetaMask Delegation Framework redelegation, and decodes PAYMENT-RESPONSE.
//
// Specs: coinbase/x402 specs/x402-specification-v2.md, transports-v2/http.md and
// schemes/exact/scheme_exact_evm.md (checked 2026-11-27). The package makes no network
// calls and holds no keys.
package x402

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"accesslayer/internal/chain/build"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// Version is the only x402 protocol version the client speaks.
const Version = 2

const (
	// SchemeExact is the only scheme the client pays.
	SchemeExact = "exact"
	// MethodERC7710 is the only asset transfer method the client pays.
	MethodERC7710 = "erc7710"
	// MaxTimeoutSeconds bounds a requirement's maxTimeoutSeconds.
	MaxTimeoutSeconds = 600
	// MaxAccepts bounds how many requirements a PAYMENT-REQUIRED may list.
	MaxAccepts = 16
)

var (
	// ErrMalformed reports an x402 header that does not decode.
	ErrMalformed = errors.New("x402: malformed header")
	// ErrUnsupported reports a PAYMENT-REQUIRED with no requirement the app can pay.
	ErrUnsupported = errors.New("x402: no payable requirement")
)

// Resource describes the paid resource.
type Resource struct {
	URL         string `json:"url"`
	Description string `json:"description,omitempty"`
	MimeType    string `json:"mimeType,omitempty"`
}

// PaymentRequired is the decoded PAYMENT-REQUIRED header.
type PaymentRequired struct {
	Version  int               `json:"x402Version"`
	Error    string            `json:"error,omitempty"`
	Resource *Resource         `json:"resource"`
	Accepts  []json.RawMessage `json:"accepts"`
}

// requirement is one element of accepts.
type requirement struct {
	Scheme            string          `json:"scheme"`
	Network           string          `json:"network"`
	Amount            string          `json:"amount"`
	Asset             string          `json:"asset"`
	PayTo             string          `json:"payTo"`
	MaxTimeoutSeconds int64           `json:"maxTimeoutSeconds"`
	Extra             json.RawMessage `json:"extra"`
}

// erc7710Extra is the requirement's extra object as MetaMask's x402 server publishes it
// (@metamask/x402 1.0.0, x402Erc7710Server): facilitatorAddresses comes from the
// facilitator's /supported response. The client requires it, so that only those
// addresses can redeem the payment (DA-51).
type erc7710Extra struct {
	AssetTransferMethod  string   `json:"assetTransferMethod"`
	FacilitatorAddresses []string `json:"facilitatorAddresses"`
}

// Offer is a requirement the app can pay, with typed fields.
type Offer struct {
	Raw      json.RawMessage // the requirement exactly as offered, echoed as "accepted"
	Resource *Resource
	ChainID  core.ChainID
	Token    registry.Token
	PayTo    core.Address
	Amount   core.Units
	Timeout  int64
	// Facilitators are the addresses that may redeem the payment, ascending, no duplicates.
	Facilitators []core.Address
}

// FacilitatorList returns the facilitators as comma-separated checksummed addresses.
func (o Offer) FacilitatorList() string {
	parts := make([]string, len(o.Facilitators))
	for i, f := range o.Facilitators {
		parts[i] = f.Checksum()
	}
	return strings.Join(parts, ",")
}

// Network returns the CAIP-2 network identifier for chainID.
func Network(chainID core.ChainID) string { return "eip155:" + strconv.FormatUint(uint64(chainID), 10) }

// DecodeRequired decodes a base64 PAYMENT-REQUIRED header.
func DecodeRequired(header string) (PaymentRequired, error) {
	var pr PaymentRequired
	if err := decodeHeader(header, &pr); err != nil {
		return PaymentRequired{}, err
	}
	if pr.Version != Version || len(pr.Accepts) == 0 || len(pr.Accepts) > MaxAccepts || resourceURL(pr.Resource) == nil {
		return PaymentRequired{}, ErrMalformed
	}
	return pr, nil
}

func decodeHeader(header string, v any) error {
	raw, err := base64.StdEncoding.DecodeString(header)
	if err != nil {
		if raw, err = base64.RawStdEncoding.DecodeString(header); err != nil {
			return ErrMalformed
		}
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return ErrMalformed
	}
	return nil
}

// Select returns the first requirement in pr the app can pay on chainID: scheme exact,
// method erc7710, the registered USDC token, a valid recipient and facilitator, a positive
// amount and a bounded timeout.
func Select(pr PaymentRequired, chainID core.ChainID, reg registry.Registry) (Offer, error) {
	for _, raw := range pr.Accepts {
		if o, ok := parseOffer(raw, chainID, reg); ok {
			o.Resource = pr.Resource
			return o, nil
		}
	}
	return Offer{}, ErrUnsupported
}

func parseOffer(raw json.RawMessage, chainID core.ChainID, reg registry.Registry) (Offer, bool) {
	if chainID != reg.ChainID || !chainID.IsAllowed() {
		return Offer{}, false
	}
	var r requirement
	if json.Unmarshal(raw, &r) != nil || r.Scheme != SchemeExact || r.Network != Network(chainID) {
		return Offer{}, false
	}
	var extra erc7710Extra
	if len(r.Extra) == 0 || json.Unmarshal(r.Extra, &extra) != nil || extra.AssetTransferMethod != MethodERC7710 {
		return Offer{}, false
	}
	if r.MaxTimeoutSeconds <= 0 || r.MaxTimeoutSeconds > MaxTimeoutSeconds {
		return Offer{}, false
	}
	asset, err := core.ParseAddress(r.Asset)
	if err != nil {
		return Offer{}, false
	}
	token, ok := reg.BySymbol("USDC")
	if !ok || token.IsNative() || token.Address != asset {
		return Offer{}, false
	}
	payTo, err := core.ParseAddress(r.PayTo)
	if err != nil || payTo.IsZero() || payTo == asset || registry.IsReserved(payTo) || registry.IsFrameworkContract(payTo) || reg.IsTokenContract(payTo) {
		return Offer{}, false
	}
	facs, ok := parseFacilitators(extra.FacilitatorAddresses, reg)
	if !ok {
		return Offer{}, false
	}
	amount, ok := parseAmount(r.Amount)
	if !ok {
		return Offer{}, false
	}
	return Offer{Raw: raw, ChainID: chainID, Token: token, PayTo: payTo, Amount: amount, Timeout: r.MaxTimeoutSeconds, Facilitators: facs}, true
}

// parseFacilitators validates every listed address and returns them ascending without
// duplicates. An offer that names no facilitator, or an unusable one, is not payable.
func parseFacilitators(list []string, reg registry.Registry) ([]core.Address, bool) {
	if len(list) == 0 || len(list) > build.MaxX402Facilitators {
		return nil, false
	}
	out := make([]core.Address, 0, len(list))
	for _, s := range list {
		f, err := core.ParseAddress(s)
		if err != nil || f.IsZero() || f == build.AnyDelegate || registry.IsReserved(f) ||
			registry.IsFrameworkContract(f) || reg.IsTokenContract(f) {
			return nil, false
		}
		out = append(out, f)
	}
	slices.SortFunc(out, func(a, b core.Address) int { return bytes.Compare(a[:], b[:]) })
	return slices.Compact(out), true
}

func parseAmount(s string) (core.Units, bool) {
	if s == "" || len(s) > 78 || strings.TrimLeft(s, "0123456789") != "" || (len(s) > 1 && s[0] == '0') {
		return core.Units{}, false
	}
	v, ok := new(big.Int).SetString(s, 10)
	if !ok || v.Sign() <= 0 {
		return core.Units{}, false
	}
	u, err := core.UnitsFromBigInt(v)
	return u, err == nil
}

// ResourceHost returns the host of the offer's resource URL, or "".
func (o Offer) ResourceHost() string {
	if u := resourceURL(o.Resource); u != nil {
		return u.Hostname()
	}
	return ""
}

func resourceURL(r *Resource) *url.URL {
	if r == nil || strings.ContainsAny(r.URL, "#\\ \t\r\n") {
		return nil
	}
	u, err := url.Parse(r.URL)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Hostname() == "" || u.User != nil || strings.HasSuffix(u.Host, ":") {
		return nil
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
			return nil
		}
	}
	return u
}

// payload is the erc7710 PaymentPayload.payload object.
type payload struct {
	DelegationManager string `json:"delegationManager"`
	PermissionContext string `json:"permissionContext"`
	Delegator         string `json:"delegator"`
}

type paymentPayload struct {
	Version  int             `json:"x402Version"`
	Resource *Resource       `json:"resource,omitempty"`
	Accepted json.RawMessage `json:"accepted"`
	Payload  payload         `json:"payload"`
}

// EncodePayment returns the base64 PAYMENT-SIGNATURE header for an offer paid by
// delegator through permissionContext.
func EncodePayment(o Offer, delegator core.Address, permissionContext []byte) (string, error) {
	if len(o.Raw) == 0 || delegator.IsZero() || len(permissionContext) == 0 {
		return "", ErrMalformed
	}
	b, err := json.Marshal(paymentPayload{
		Version:  Version,
		Resource: o.Resource,
		Accepted: o.Raw,
		Payload: payload{
			DelegationManager: registry.FrameworkAddress(registry.DelegationManager).Checksum(),
			PermissionContext: fmt.Sprintf("0x%x", permissionContext),
			Delegator:         delegator.Checksum(),
		},
	})
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// Payment is a decoded PAYMENT-SIGNATURE, as a resource server or facilitator sees it.
type Payment struct {
	Offer             Offer
	DelegationManager core.Address
	PermissionContext []byte
	Delegator         core.Address
}

// DecodePayment decodes a PAYMENT-SIGNATURE header against chainID and reg.
func DecodePayment(header string, chainID core.ChainID, reg registry.Registry) (Payment, error) {
	var pp paymentPayload
	if err := decodeHeader(header, &pp); err != nil {
		return Payment{}, err
	}
	if pp.Version != Version || (pp.Resource != nil && resourceURL(pp.Resource) == nil) {
		return Payment{}, ErrMalformed
	}
	o, ok := parseOffer(pp.Accepted, chainID, reg)
	if !ok {
		return Payment{}, ErrUnsupported
	}
	o.Resource = pp.Resource
	dm, err1 := core.ParseAddress(pp.Payload.DelegationManager)
	del, err2 := core.ParseAddress(pp.Payload.Delegator)
	ctxHex := strings.TrimPrefix(pp.Payload.PermissionContext, "0x")
	pc, err3 := hexDecode(ctxHex)
	if err1 != nil || err2 != nil || err3 != nil || len(pc) == 0 {
		return Payment{}, ErrMalformed
	}
	return Payment{Offer: o, DelegationManager: dm, PermissionContext: pc, Delegator: del}, nil
}

func hexDecode(s string) ([]byte, error) {
	if len(s)%2 != 0 {
		return nil, ErrMalformed
	}
	out := make([]byte, len(s)/2)
	for i := 0; i < len(out); i++ {
		v, err := strconv.ParseUint(s[2*i:2*i+2], 16, 8)
		if err != nil {
			return nil, ErrMalformed
		}
		out[i] = byte(v)
	}
	return out, nil
}

// Settlement is the decoded PAYMENT-RESPONSE header.
type Settlement struct {
	Success     bool   `json:"success"`
	ErrorReason string `json:"errorReason,omitempty"`
	Transaction string `json:"transaction"`
	Network     string `json:"network"`
	Payer       string `json:"payer,omitempty"`
}

// DecodeSettlement decodes a base64 PAYMENT-RESPONSE header. Transaction is kept only
// when it is a 0x-prefixed 32-byte hash; ErrorReason is cut to 64 safe characters.
func DecodeSettlement(header string) (Settlement, error) {
	var s Settlement
	if err := decodeHeader(header, &s); err != nil {
		return Settlement{}, err
	}
	if len(s.Transaction) != 66 || !strings.HasPrefix(s.Transaction, "0x") {
		s.Transaction = ""
	} else if _, err := hexDecode(s.Transaction[2:]); err != nil {
		s.Transaction = ""
	}
	s.ErrorReason = safeReason(s.ErrorReason)
	return s, nil
}

func safeReason(s string) string {
	var b strings.Builder
	for _, r := range s {
		if b.Len() >= 64 {
			break
		}
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// EncodeRequired and EncodeSettlement build headers for the loopback demo server and
// tests. The client never sends them.
func EncodeRequired(pr PaymentRequired) (string, error) {
	b, err := json.Marshal(pr)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// EncodeSettlement builds a PAYMENT-RESPONSE header (demo server and tests only).
func EncodeSettlement(s Settlement) (string, error) {
	b, err := json.Marshal(s)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// Requirement builds one erc7710 accepts element (demo server and tests only).
func Requirement(chainID core.ChainID, token, payTo core.Address, facilitators []core.Address, amount core.Units, timeout int64) (json.RawMessage, error) {
	list := make([]string, len(facilitators))
	for i, f := range facilitators {
		list[i] = f.Checksum()
	}
	extra, err := json.Marshal(erc7710Extra{AssetTransferMethod: MethodERC7710, FacilitatorAddresses: list})
	if err != nil {
		return nil, err
	}
	return json.Marshal(requirement{
		Scheme: SchemeExact, Network: Network(chainID), Amount: amount.String(), Asset: token.Checksum(),
		PayTo: payTo.Checksum(), MaxTimeoutSeconds: timeout, Extra: extra,
	})
}
