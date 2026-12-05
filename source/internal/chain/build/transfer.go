// Package build constructs canonical unsigned transaction payloads for ETH
// transfers, ERC-20 transfers, EIP-7702/ERC-7821 atomic batches, and MetaMask
// Delegation Framework v1.3.0 redemptions using pure Go ABI encoding.
package build

import (
	"errors"
	"strings"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// ErrInvalidPayment indicates a malformed, zero, or unsupported payment request.
var ErrInvalidPayment = errors.New("build: invalid payment")

// Transfer builds the canonical unsigned payload for an ETH or ERC-20 transfer.
func Transfer(payment chain.Payment) (chain.Payload, error) {
	if err := payment.ChainID.Validate(); err != nil {
		return chain.Payload{}, ErrInvalidPayment
	}
	if payment.From.IsZero() || payment.To.IsZero() || payment.Amount.IsZero() {
		return chain.Payload{}, ErrInvalidPayment
	}
	payload := chain.Payload{
		ChainID: payment.ChainID,
		From:    payment.From,
	}
	if strings.EqualFold(payment.Asset, "ETH") && payment.Token.IsZero() {
		payload.To = payment.To
		payload.Value = payment.Amount
		return payload, nil
	}
	if payment.Asset == "" || strings.EqualFold(payment.Asset, "ETH") || payment.Token.IsZero() {
		return chain.Payload{}, ErrInvalidPayment
	}
	payload.To = payment.Token
	payload.Data = make([]byte, 68)
	copy(payload.Data[:4], registry.SelectorTransfer[:])
	copy(payload.Data[16:36], payment.To[:])
	payment.Amount.BigInt().FillBytes(payload.Data[36:68])
	return payload, nil
}

// ETH builds a native ETH transfer payload.
func ETH(chainID core.ChainID, from, to core.Address, amount core.Units) (chain.Payload, error) {
	return Transfer(chain.Payment{
		ChainID:  chainID,
		From:     from,
		To:       to,
		Asset:    "ETH",
		Amount:   amount,
		Decimals: 18,
	})
}

// ERC20 builds an ERC-20 transfer(address,uint256) payload.
func ERC20(chainID core.ChainID, from, token, to core.Address, amount core.Units) (chain.Payload, error) {
	return Transfer(chain.Payment{
		ChainID: chainID,
		From:    from,
		To:      to,
		Asset:   "ERC20",
		Token:   token,
		Amount:  amount,
	})
}
