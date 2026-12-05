package walletbridge

import (
	"encoding/hex"
	"fmt"
	"math/big"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

var gmxExchangeRouter = mustBridgeAddress("0x3Fb6d5429612588510341eA60AacC282dB264295")

func validateGMXRequest(req SignTxRequest, owner core.Address) (core.Address, *sessionSignTx, error) {
	bad := func(s string) (core.Address, *sessionSignTx, error) {
		return core.Address{}, nil, fmt.Errorf("%w: gmx %s", ErrInvalidSignRequest, s)
	}
	to, e := parseStrictEIP55(req.To)
	if e != nil || to != gmxExchangeRouter {
		return bad("target")
	}
	o, key, e := decode.GMXCall(to, req.Data, req.ValueWei.BigInt(), owner)
	if e != nil {
		return bad("call")
	}
	s := req.Summary
	if key != nil {
		if s.Kind != "gmx_cancel" || s.Recipient != owner.Checksum() || s.Amount != hex.EncodeToString(key[:]) {
			return bad("cancel summary")
		}
	} else {
		if s.Kind != "gmx_order" || s.Recipient != owner.Checksum() || s.Market != o.Market.Checksum() || s.OrderType != o.Kind || s.SizeUSD != o.SizeUSD.String() || s.Trigger != o.Trigger.String() || s.Acceptable != o.Acceptable.String() || s.ExecutionFee != o.ExecutionFee.String() || s.Amount != o.Collateral.String() {
			return bad("order summary")
		}
		side := "short"
		if o.IsLong {
			side = "long"
		}
		if s.Side != side {
			return bad("side")
		}
	}
	clean := s
	feeHex := ""
	if req.MaxFeePerGas != nil {
		if req.MaxFeePerGas.Sign() <= 0 || req.MaxFeePerGas.BitLen() > 256 {
			return bad("max fee")
		}
		feeHex = "0x" + req.MaxFeePerGas.Text(16)
	}
	return owner, &sessionSignTx{From: owner.Checksum(), To: to.Checksum(), ValueHex: "0x" + new(big.Int).Set(req.ValueWei.BigInt()).Text(16), DataHex: "0x" + hex.EncodeToString(req.Data), MaxFeePerGasHex: feeHex, Summary: clean}, nil
}
