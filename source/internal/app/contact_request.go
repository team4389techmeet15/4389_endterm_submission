package app

import (
	"context"
	"fmt"
	"strings"

	"accesslayer/internal/chain/registry"
)

type CreatePaymentRequestRequest struct {
	Asset  string `json:"asset"`
	Amount string `json:"amount"`
}

type CreatePaymentRequestResponse struct {
	URL string `json:"url"`
}

// CreatePaymentRequest builds an ERC-681 link to the current wallet without sending a transaction.
func (a *API) CreatePaymentRequest(ctx context.Context, req CreatePaymentRequestRequest) (CreatePaymentRequestResponse, error) {
	if err := a.requireStore(); err != nil {
		return CreatePaymentRequestResponse{}, err
	}
	wallet, err := a.store.GetWalletState(ctx)
	if err != nil {
		return CreatePaymentRequestResponse{}, err
	}
	if wallet == nil || wallet.Address.IsZero() {
		return CreatePaymentRequestResponse{}, NewError("wallet_required", "Connect a wallet or set a watch address first.")
	}
	_, profile, err := a.activeChainProfile(ctx, 0)
	if err != nil {
		return CreatePaymentRequestResponse{}, err
	}
	reg, err := registry.Load(profile.ChainID)
	if err != nil {
		return CreatePaymentRequestResponse{}, err
	}
	token, ok := reg.BySymbol(strings.TrimSpace(req.Asset))
	if !ok {
		return CreatePaymentRequestResponse{}, NewError("invalid_asset", "Choose an asset on the active network.")
	}
	amount, err := parseGrantAmount(req.Amount, token.Decimals)
	if err != nil {
		return CreatePaymentRequestResponse{}, NewError("invalid_amount", "Enter a positive amount within the token's precision.")
	}
	url := fmt.Sprintf("ethereum:%s@%d?value=%s", wallet.Address.Checksum(), profile.ChainID, amount.String())
	if !token.Address.IsZero() {
		url = fmt.Sprintf("ethereum:%s@%d/transfer?address=%s&uint256=%s", token.Address.Checksum(), profile.ChainID, wallet.Address.Checksum(), amount.String())
	}
	return CreatePaymentRequestResponse{URL: url}, nil
}
