package walletbridge

import (
	"bytes"
	"encoding/hex"
	"fmt"

	"accesslayer/internal/core"
)

// sepoliaWETH is WETH9 on Ethereum Sepolia, the one WETH that every wallet-page kind accepts.
var sepoliaWETH = mustBridgeAddress("0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14")

func validateWrapRequest(req SignTxRequest, owner core.Address) (core.Address, *sessionSignTx, error) {
	bad := func(s string) (core.Address, *sessionSignTx, error) {
		return core.Address{}, nil, fmt.Errorf("%w: wrap %s", ErrInvalidSignRequest, s)
	}
	if core.ChainID(req.ChainID) != core.Sepolia {
		return bad("chain")
	}
	to, e := parseStrictEIP55(req.To)
	if e != nil {
		return bad("target")
	}
	s := req.Summary
	switch s.Kind {
	case "weth_wrap":
		if to != sepoliaWETH || s.Asset != "WETH" || s.Decimals != 18 {
			return bad("wrap target")
		}
		amount, e := core.ParseUnits(s.Amount)
		if e != nil || amount.IsZero() || req.ValueWei != amount || !bytes.Equal(req.Data, []byte{0xd0, 0xe3, 0x0d, 0xb0}) {
			return bad("wrap call")
		}
	default:
		return bad("kind")
	}
	feeHex := ""
	if req.MaxFeePerGas != nil {
		if req.MaxFeePerGas.Sign() <= 0 || req.MaxFeePerGas.BitLen() > 256 {
			return bad("max fee")
		}
		feeHex = "0x" + req.MaxFeePerGas.Text(16)
	}
	return owner, &sessionSignTx{From: owner.Checksum(), To: to.Checksum(), ValueHex: "0x" + req.ValueWei.BigInt().Text(16), DataHex: "0x" + hex.EncodeToString(req.Data), MaxFeePerGasHex: feeHex, Summary: s}, nil
}
