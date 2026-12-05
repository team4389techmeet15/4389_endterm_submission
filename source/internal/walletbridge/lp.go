package walletbridge

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"time"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

var (
	lpSepoliaUSDC = mustBridgeAddress("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	lpSepoliaWETH = mustBridgeAddress("0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14")
)

func validateLPRequest(req SignTxRequest, owner core.Address) (core.Address, *sessionSignTx, error) {
	to, err := parseStrictEIP55(req.To)
	data := "0x" + hex.EncodeToString(req.Data)
	if err != nil || req.ChainID != core.Sepolia || !req.ValueWei.IsZero() || req.Summary.LPData != data ||
		decode.LP(req.Summary.Kind, to, owner, req.Data, time.Now()) != nil {
		return core.Address{}, nil, fmt.Errorf("%w: V3 liquidity payload", ErrInvalidSignRequest)
	}
	if req.Summary.Kind == "lp_approve" {
		_, n, err := decode.ApproveRaw(req.Data)
		tokenOK := (to == lpSepoliaUSDC && req.Summary.Asset == "USDC" && req.Summary.Decimals == 6) ||
			(to == lpSepoliaWETH && req.Summary.Asset == "WETH" && req.Summary.Decimals == 18)
		if err != nil || !tokenOK || n.String() != req.Summary.Amount {
			return core.Address{}, nil, fmt.Errorf("%w: V3 liquidity approval", ErrInvalidSignRequest)
		}
	} else {
		if req.Summary.Recipient != owner.Checksum() {
			return core.Address{}, nil, fmt.Errorf("%w: V3 liquidity recipient", ErrInvalidSignRequest)
		}
		switch req.Summary.Kind {
		case "lp_increase", "lp_collect", "lp_burn":
			tokenID := new(big.Int).SetBytes(req.Data[4:36])
			if tokenID.String() != req.Summary.Amount {
				return core.Address{}, nil, fmt.Errorf("%w: V3 liquidity position ID", ErrInvalidSignRequest)
			}
		case "lp_decrease":
			tokenID := new(big.Int).SetBytes(req.Data[4+5*32+4 : 4+5*32+36])
			if tokenID.String() != req.Summary.Amount {
				return core.Address{}, nil, fmt.Errorf("%w: V3 liquidity position ID", ErrInvalidSignRequest)
			}
		}
	}
	return owner, &sessionSignTx{From: owner.Checksum(), To: to.Checksum(), ValueHex: "0x0", DataHex: data, Summary: req.Summary}, nil
}
