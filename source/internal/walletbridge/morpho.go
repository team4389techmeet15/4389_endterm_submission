package walletbridge

import (
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/chain/decode"
	"accesslayer/internal/core"
)

var morphoPinnedVaultAsset = mustBridgeAddress("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238")

type morphoTokenMeta struct {
	symbol   string
	decimals uint8
}

var morphoTokenInfo = map[core.Address]morphoTokenMeta{
	mustBridgeAddress("0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238"): {symbol: "USDC", decimals: 6},
	mustBridgeAddress("0x94a9D9AC8a22534E3FaCa9F4e7F2E2cf85d5E4C8"): {symbol: "Aave USDC", decimals: 6},
	mustBridgeAddress("0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14"): {symbol: "WETH", decimals: 18},
}

func morphoWord(data []byte, i int) []byte {
	if 4+(i+1)*32 > len(data) {
		return nil
	}
	return data[4+i*32 : 4+(i+1)*32]
}

func morphoWordAddr(data []byte, i int) (core.Address, bool) {
	w := morphoWord(data, i)
	if len(w) != 32 {
		return core.Address{}, false
	}
	for _, b := range w[:12] {
		if b != 0 {
			return core.Address{}, false
		}
	}
	var a core.Address
	copy(a[:], w[12:])
	return a, true
}

func morphoWordUint(data []byte, i int) *big.Int {
	w := morphoWord(data, i)
	if len(w) != 32 {
		return nil
	}
	return new(big.Int).SetBytes(w)
}

func morphoSummaryMatchesCalldata(kind string, to core.Address, data []byte, s CallSummary) bool {
	matchesToken := func(tok core.Address) bool {
		meta, ok := morphoTokenInfo[tok]
		return ok && s.Asset == meta.symbol && s.Decimals == meta.decimals
	}
	matchesAnyToken := func() bool {
		for _, meta := range morphoTokenInfo {
			if s.Asset == meta.symbol && s.Decimals == meta.decimals {
				return true
			}
		}
		return false
	}
	switch kind {
	case "morpho_approve", "morpho_approve_vault":
		_, n, err := decode.ApproveRaw(data)
		return err == nil && matchesToken(to) && n.String() == s.Amount
	case "morpho_vault_deposit", "morpho_vault_withdraw", "morpho_vault_redeem":
		amt := morphoWordUint(data, 0)
		return amt != nil && matchesToken(morphoPinnedVaultAsset) && amt.String() == s.Amount
	case "morpho_myvault_deposit", "morpho_myvault_withdraw", "morpho_myvault_redeem":
		amt := morphoWordUint(data, 0)
		return amt != nil && matchesAnyToken() && amt.String() == s.Amount
	case "morpho_supply", "morpho_borrow":
		loan, ok := morphoWordAddr(data, 0)
		amt := morphoWordUint(data, 5)
		return ok && amt != nil && matchesToken(loan) && amt.String() == s.Amount
	case "morpho_withdraw", "morpho_repay":
		loan, ok := morphoWordAddr(data, 0)
		assets, shares := morphoWordUint(data, 5), morphoWordUint(data, 6)
		amt := assets
		if amt == nil || amt.Sign() == 0 {
			amt = shares
		}
		return ok && amt != nil && matchesToken(loan) && amt.String() == s.Amount
	case "morpho_collateral_supply", "morpho_collateral_withdraw":
		coll, ok := morphoWordAddr(data, 1)
		amt := morphoWordUint(data, 5)
		return ok && amt != nil && matchesToken(coll) && amt.String() == s.Amount
	case "morpho_market_create", "morpho_liquidate":
		loan, ok := morphoWordAddr(data, 0)
		return ok && matchesToken(loan)
	case "morpho_vault_create":
		asset, ok := morphoWordAddr(data, 2)
		return ok && matchesToken(asset)
	default:
		return matchesAnyToken()
	}
}

// validateMorphoRequest checks one Morpho call (DA-100): Ethereum Sepolia, zero ETH, the
// summary carries the exact calldata, and the independent decoder accepts it for the
// signer. Summary amount, asset, and decimals are bound to the decoded calldata.
//
// A single transaction may not be an approval: an approval exists only inside a batch
// with the action that spends it (checkMorphoBatch, DA-44).
func validateMorphoRequest(req SignTxRequest, owner core.Address, inBatch bool) (core.Address, *sessionSignTx, error) {
	to, err := parseStrictEIP55(req.To)
	data := "0x" + hex.EncodeToString(req.Data)
	if err != nil || req.ChainID != core.Sepolia || !req.ValueWei.IsZero() || req.Summary.LPData != data ||
		decode.Morpho(req.Summary.Kind, to, owner, req.Data) != nil {
		return core.Address{}, nil, fmt.Errorf("%w: Morpho payload", ErrInvalidSignRequest)
	}
	if morphoIsApproval(req.Summary.Kind) && !inBatch {
		return core.Address{}, nil, fmt.Errorf("%w: a Morpho approval needs its action in the same batch", ErrInvalidSignRequest)
	}
	if !morphoIsApproval(req.Summary.Kind) && req.Summary.Recipient != owner.Checksum() {
		return core.Address{}, nil, fmt.Errorf("%w: Morpho recipient", ErrInvalidSignRequest)
	}
	if !morphoSummaryMatchesCalldata(req.Summary.Kind, to, req.Data, req.Summary) {
		return core.Address{}, nil, fmt.Errorf("%w: Morpho summary mismatch", ErrInvalidSignRequest)
	}
	return owner, &sessionSignTx{From: owner.Checksum(), To: to.Checksum(), ValueHex: "0x0", DataHex: data, Summary: req.Summary}, nil
}

// morphoCurationKinds change an own vault's configuration. They batch only with each
// other, all to the same vault.
var morphoCurationKinds = map[string]bool{
	"morpho_vault_cap": true, "morpho_vault_accept_cap": true, "morpho_vault_queue": true,
	"morpho_vault_reallocate": true, "morpho_vault_fee_recipient": true, "morpho_vault_fee": true,
	"morpho_vault_name": true, "morpho_vault_symbol": true,
}

func morphoIsApproval(kind string) bool {
	return kind == "morpho_approve" || kind == "morpho_approve_vault"
}

// checkMorphoBatch shapes a batch with a Morpho call. Either every call is a curation call
// to one vault, or the batch is an optional WETH wrap first, exact approvals, exactly one
// Morpho action, and after a repay or a liquidation an optional approval reset to 0. Every
// approval names the action's own target, so no approval outlives the batch's purpose. An
// own-vault approval only precedes a deposit into that vault. Creating a market or a vault
// is a single transaction, never a batch.
func checkMorphoBatch(calls []sessionCall) error {
	curation := 0
	for _, c := range calls {
		if morphoCurationKinds[c.Summary.Kind] {
			curation++
		}
		if c.Summary.Kind == "morpho_market_create" || c.Summary.Kind == "morpho_vault_create" {
			return errors.New("creating a Morpho market or vault is a single transaction")
		}
	}
	if curation > 0 {
		if curation != len(calls) || len(calls) > 4 {
			return errors.New("a Morpho vault curation batch carries only curation calls, at most four")
		}
		for _, c := range calls {
			if !strings.EqualFold(c.To, calls[0].To) {
				return errors.New("a Morpho vault curation batch names one vault")
			}
		}
		return nil
	}
	action := -1
	for i, c := range calls {
		if decode.MorphoKind(c.Summary.Kind) && !morphoIsApproval(c.Summary.Kind) {
			if action >= 0 {
				return errors.New("a Morpho batch carries exactly one Morpho action")
			}
			action = i
		}
	}
	if action < 0 {
		return errors.New("a Morpho batch needs a Morpho action")
	}
	target, kind := calls[action].To, calls[action].Summary.Kind
	actionData, _ := hex.DecodeString(strings.TrimPrefix(calls[action].DataHex, "0x"))
	canApprove, actionToken, exactAmount, allowReset := morphoApprovalSpec(kind, actionData)
	preCount, postCount := 0, 0
	var preToken, postToken string
	var preAsset string
	var preDecimals uint8
	var preAmount *big.Int
	for i, c := range calls {
		switch {
		case i == action:
		case c.Summary.Kind == "weth_wrap":
			if i != 0 {
				return errors.New("a WETH wrap comes first in a Morpho batch")
			}
		case morphoIsApproval(c.Summary.Kind):
			if !canApprove {
				return errors.New("this Morpho action does not take an approval")
			}
			data, _ := hex.DecodeString(strings.TrimPrefix(c.DataHex, "0x"))
			spender, amount, err := decode.ApproveRaw(data)
			if err != nil || !strings.EqualFold(spender.Checksum(), target) {
				return errors.New("a Morpho approval names the batch's own action target")
			}
			if !actionToken.IsZero() && !strings.EqualFold(c.To, actionToken.Checksum()) {
				return errors.New("a Morpho approval names the action's token")
			}
			if c.Summary.Kind == "morpho_approve_vault" && (kind != "morpho_myvault_deposit" || i > action) {
				return errors.New("an own-vault approval only precedes a deposit into that vault")
			}
			if i > action {
				if amount.Sign() != 0 || !allowReset {
					return errors.New("only a zero approval may follow a Morpho repay or liquidation")
				}
				postCount++
				postToken = strings.ToLower(c.To)
			} else {
				if amount.Sign() == 0 {
					return errors.New("an approval before a Morpho action is positive")
				}
				preCount++
				preToken = strings.ToLower(c.To)
				preAsset = c.Summary.Asset
				preDecimals = c.Summary.Decimals
				preAmount = amount
			}
		default:
			return fmt.Errorf("call kind %q cannot join a Morpho batch", c.Summary.Kind)
		}
	}
	if preCount > 1 || postCount > 1 {
		return errors.New("a Morpho batch takes at most one approval before and one reset after its action")
	}
	if preCount == 1 && postCount == 1 && preToken != postToken {
		return errors.New("a Morpho approval reset names the approved token")
	}
	if preCount == 1 {
		if kind == "morpho_myvault_deposit" && (calls[action].Summary.Asset != preAsset || calls[action].Summary.Decimals != preDecimals) {
			return errors.New("a Morpho own-vault deposit summary matches the approved token")
		}
		hasReset := postCount == 1 && allowReset && preToken == postToken
		if exactAmount == nil {
			if !hasReset {
				return errors.New("a buffered Morpho approval needs a zero approval after the action")
			}
		} else if !hasReset && preAmount.Cmp(exactAmount) != 0 {
			return errors.New("a Morpho approval equals its action's calldata amount")
		}
	}
	return nil
}

// morphoApprovalSpec reads the spending token and exact calldata amount directly from the
// Morpho action's calldata so batch approval bounds never trust an unchecked summary field.
func morphoApprovalSpec(kind string, data []byte) (canApprove bool, token core.Address, exact *big.Int, allowReset bool) {
	switch kind {
	case "morpho_vault_deposit":
		return true, morphoPinnedVaultAsset, morphoWordUint(data, 0), false
	case "morpho_myvault_deposit":
		return true, core.Address{}, morphoWordUint(data, 0), false
	case "morpho_supply":
		tok, ok := morphoWordAddr(data, 0)
		if !ok {
			return false, core.Address{}, nil, false
		}
		return true, tok, morphoWordUint(data, 5), false
	case "morpho_collateral_supply":
		tok, ok := morphoWordAddr(data, 1)
		if !ok {
			return false, core.Address{}, nil, false
		}
		return true, tok, morphoWordUint(data, 5), false
	case "morpho_repay":
		tok, ok := morphoWordAddr(data, 0)
		if !ok {
			return false, core.Address{}, nil, false
		}
		if assets := morphoWordUint(data, 5); assets != nil && assets.Sign() > 0 {
			return true, tok, assets, true
		}
		return true, tok, nil, true
	case "morpho_liquidate":
		tok, ok := morphoWordAddr(data, 0)
		if !ok {
			return false, core.Address{}, nil, false
		}
		return true, tok, nil, true
	default:
		return false, core.Address{}, nil, false
	}
}
