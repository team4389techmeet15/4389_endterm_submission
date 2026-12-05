package decode

import (
	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"bytes"
	"fmt"
	"math/big"
)

var cctpSelector = []byte{0x77, 0x9b, 0x43, 0x2d}

// cctpUSDC is the USDC that Circle burns on Sepolia, from the Sepolia protocol list.
var cctpUSDC = func() core.Address {
	p, err := registry.LoadProtocols(core.Sepolia)
	if err != nil || p.CCTP == nil {
		panic("decode: Sepolia protocol list has no cctp section")
	}
	return p.CCTP.USDC
}()
var cctpHook = [32]byte{0x63, 0x63, 0x74, 0x70, 0x2d, 0x66, 0x6f, 0x72, 0x77, 0x61, 0x72, 0x64}

type CCTPBurn struct {
	Amount   *big.Int
	Domain   uint32
	MaxFee   *big.Int
	Finality uint32
}

func CCTPForwardBurn(data []byte, owner core.Address) (CCTPBurn, error) {
	bad := func(s string) (CCTPBurn, error) { return CCTPBurn{}, fmt.Errorf("%w: cctp %s", ErrMalformed, s) }
	if len(data) != 4+10*32 || !bytes.Equal(data[:4], cctpSelector) {
		return bad("call")
	}
	w := func(i int) []byte { return data[4+i*32 : 4+(i+1)*32] }
	u := func(i int) *big.Int { return new(big.Int).SetBytes(w(i)) }
	recipient, ok := addr(w(2))
	token, tok := addr(w(3))
	if !ok || !tok || recipient != owner || token != cctpUSDC || u(4).Sign() != 0 || u(7).Cmp(big.NewInt(256)) != 0 || u(8).Cmp(big.NewInt(32)) != 0 || !bytes.Equal(w(9), cctpHook[:]) {
		return bad("beneficiary or hook")
	}
	domain, finality := u(1), u(6)
	if !domain.IsUint64() || !finality.IsUint64() || (domain.Uint64() != 2 && domain.Uint64() != 3 && domain.Uint64() != 6) || (finality.Uint64() != 1000 && finality.Uint64() != 2000) || u(0).Sign() <= 0 || u(5).Cmp(u(0)) >= 0 {
		return bad("terms")
	}
	return CCTPBurn{u(0), uint32(domain.Uint64()), u(5), uint32(finality.Uint64())}, nil
}

// decodeCCTPBurnWithHook reads a forwarding burn with the terms that CCTPForwardBurn
// accepts: no value, the mint recipient as an address word, the Sepolia USDC, any
// caller, the forwarding hook, a destination domain of OP, Arbitrum or Base, and a
// maximum fee below the amount.
func decodeCCTPBurnWithHook(p chain.Payload, _ Targets) (DefiCall, error) {
	if !p.Value.IsZero() {
		return DefiCall{}, malformed("cctp burn must not carry value")
	}
	if len(p.Data) != 4+10*wordSize {
		return DefiCall{}, malformed("cctp call")
	}
	recipient, ok := addr(p.Data[4+2*wordSize : 4+3*wordSize])
	if !ok || recipient.IsZero() {
		return DefiCall{}, malformed("cctp recipient")
	}
	b, err := CCTPForwardBurn(p.Data, recipient)
	if err != nil {
		return DefiCall{}, err
	}
	amount, errAmount := core.UnitsFromBigInt(b.Amount)
	maxFee, errFee := core.UnitsFromBigInt(b.MaxFee)
	if errAmount != nil || errFee != nil {
		return DefiCall{}, malformed("cctp amounts")
	}
	return DefiCall{Kind: KindCCTPBurnWithHook, Target: p.To, Token: cctpUSDC, Recipient: recipient, Amount: amount,
		CCTP: CCTPCall{Domain: b.Domain, MaxFee: maxFee, Finality: b.Finality}}, nil
}
