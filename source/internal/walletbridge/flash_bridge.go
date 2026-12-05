package walletbridge

import (
	"encoding/hex"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

var (
	flashCreate2  = mustBridgeAddress("0x4e59b44847b379578588920cA78FbF26c0B4956C")
	flashUSDC     = mustBridgeAddress("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")
	baseBridge    = mustBridgeAddress("0xfd0Bf71F60660E2f608ed56e1659C450eB113120")
	opBridge      = mustBridgeAddress("0xFBb0621E0B23b5478B630BD55a5f21f67730B0F1")
	arbInbox      = mustBridgeAddress("0xaAe29B0366299461418F5324a79Afc425BE5ae21")
	cctpMessenger = mustBridgeAddress("0x8FE6B999Dc680CcFDD5Bf7EB0974218be2542DAA")
)

func validateFlashBridgeRequest(req SignTxRequest, owner core.Address) (core.Address, *sessionSignTx, error) {
	bad := func(s string) (core.Address, *sessionSignTx, error) {
		return core.Address{}, nil, fmt.Errorf("%w: %s", ErrInvalidSignRequest, s)
	}
	to, err := parseStrictEIP55(req.To)
	if err != nil {
		return bad("target")
	}
	if req.ChainID != core.Sepolia && !(req.ChainID == core.Anvil && (req.Summary.Kind == "flash_deploy" || req.Summary.Kind == "flash_arb")) {
		return bad("signing chain")
	}
	s := req.Summary
	clean := s
	switch s.Kind {
	case "flash_deploy":
		if to != flashCreate2 || !req.ValueWei.IsZero() || decode.FlashDeploy(req.Data, owner) != nil || s.Recipient != owner.Checksum() || s.Amount != "0" || s.Asset != "FLASH" {
			return bad("flash deployment")
		}
		receiver := decode.FlashReceiver(flashCreate2, owner)
		if s.Receiver != receiver.Checksum() {
			return bad("receiver")
		}
	case "flash_arb":
		if !req.ValueWei.IsZero() || to != decode.FlashReceiver(flashCreate2, owner) || s.Receiver != to.Checksum() || s.Recipient != owner.Checksum() {
			return bad("flash receiver")
		}
		p, e := decode.FlashRun(req.Data, flashUSDC, sepoliaWETH)
		if e != nil {
			return bad("flash call")
		}
		// Only a Uniswap V3 pool may lend; the receiver's Balancer path is never signed.
		if p.Source != 1 {
			return bad("flash source")
		}
		source := "uniswap"
		asset, decimals := "USDC", uint8(6)
		token := flashUSDC
		if p.BorrowToken == sepoliaWETH {
			asset, decimals, token = "WETH", 18, sepoliaWETH
		}
		if s.Source != source || s.LoanFee != p.LoanFee || s.BuyFee != p.BuyFee || s.SellFee != p.SellFee || s.Amount != p.Amount.String() || s.MinProfit != p.MinProfit.String() || s.Asset != asset || s.Decimals != decimals || !strings.EqualFold(s.Token, token.Checksum()) {
			return bad("flash summary")
		}
	case "bridge_deposit":
		name := ""
		if to == baseBridge {
			name = "Base Sepolia"
		} else if to == opBridge {
			name = "OP Sepolia"
		} else if to == arbInbox {
			name = "Arbitrum Sepolia"
		} else {
			return bad("bridge target")
		}
		if s.Destination != name || s.Asset != "ETH" || s.Decimals != 18 || s.Recipient != owner.Checksum() {
			return bad("bridge summary")
		}
		amount, ok := new(big.Int).SetString(s.Amount, 10)
		if !ok {
			return bad("bridge amount")
		}
		if to == arbInbox {
			r, e := decode.ArbitrumRetryable(req.Data, owner, req.ValueWei.BigInt())
			if e != nil || r.Amount == nil || r.Amount.Cmp(amount) != 0 {
				return bad("retryable")
			}
		} else if decode.BridgeDeposit(req.Data, owner) != nil || amount.Cmp(req.ValueWei.BigInt()) != 0 {
			return bad("bridge amount")
		}
	case "cctp_burn":
		if to != cctpMessenger || !req.ValueWei.IsZero() || s.Recipient != owner.Checksum() || s.Asset != "USDC" || s.Decimals != 6 {
			return bad("cctp summary")
		}
		b, e := decode.CCTPForwardBurn(req.Data, owner)
		if e != nil {
			return bad("cctp call")
		}
		if s.Amount != b.Amount.String() || s.Domain != b.Domain || s.MaxFee != b.MaxFee.String() || s.Finality != b.Finality {
			return bad("cctp fields")
		}
	case "cctp_approve":
		spender, amount, e := decode.ApproveRaw(req.Data)
		if e != nil || amount.Sign() <= 0 || to != flashUSDC || spender != cctpMessenger || !req.ValueWei.IsZero() || s.Asset != "USDC" || s.Token != flashUSDC.Checksum() || s.Spender != cctpMessenger.Checksum() || s.Amount != amount.String() || s.Recipient != owner.Checksum() {
			return bad("cctp approval")
		}
	default:
		return bad("kind")
	}
	return owner, &sessionSignTx{From: owner.Checksum(), To: to.Checksum(), ValueHex: unitsToHex(req.ValueWei), DataHex: "0x" + hex.EncodeToString(req.Data), Summary: clean}, nil
}

func mustBridgeAddress(s string) core.Address {
	a, err := core.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return a
}
