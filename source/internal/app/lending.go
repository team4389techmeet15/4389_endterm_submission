package app

import (
	"bytes"
	"context"
	"errors"
	"math/big"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/lending"
	"accesslayer/internal/store"
)

// DA-85. Aave V3 Sepolia reserves USDC, WETH, and LINK (internal/lending).
// The lending reserves use Aave's own test tokens, not the trading venue's.

type LendingReserveView struct {
	Asset    string `json:"asset"`
	Decimals uint8  `json:"decimals"`
	// SupplyRoom is the remaining supply capacity in base units; empty means no cap.
	SupplyRoom string `json:"supplyRoom,omitempty"`
	Available  string `json:"available"` // wallet balance of the underlying, base units
	Supplied   string `json:"supplied"`  // aToken balance, base units
}

type LendingPosition struct {
	Reserves []LendingReserveView    `json:"reserves"`
	History  []store.LendingActivity `json:"history"`
	Block    uint64                  `json:"block"`
}

func (a *API) GetLendingPosition(ctx context.Context, _ struct{}) (LendingPosition, error) {
	var result LendingPosition
	if err := a.requireStore(); err != nil {
		return result, err
	}
	ws, err := a.store.GetWalletState(ctx)
	if err != nil {
		return result, err
	}
	if ws == nil {
		return result, NewError("wallet_not_set", "Connect or watch a wallet to see lending positions.")
	}
	rt, err := a.openChain(ctx, 0)
	if err != nil {
		return result, paymentError(err)
	}
	defer rt.close()
	markets, err := lending.Reserves(rt.registry.ChainID)
	if err != nil {
		return result, NewError("unsupported_chain", err.Error())
	}
	head, err := rt.reader.RunPass(ctx, func(ctx context.Context, p *read.ReadPass) error {
		for _, m := range markets {
			if err := verifyLendingReserve(m)(ctx, p); err != nil {
				return err
			}
			v := LendingReserveView{Asset: m.Symbol, Decimals: m.Decimals}
			room, err := m.SupplyRoom(ctx, p)
			if err != nil {
				return err
			}
			if room != nil {
				v.SupplyRoom = room.String()
			}
			for _, asset := range []struct {
				token core.Address
				out   *string
			}{{m.Underlying, &v.Available}, {m.Receipt, &v.Supplied}} {
				bal, err := lendingBalance(ctx, p, asset.token, ws.Address)
				if err != nil {
					return err
				}
				*asset.out = bal.String()
			}
			result.Reserves = append(result.Reserves, v)
		}
		return nil
	})
	if err != nil {
		var apiErr *APIError
		if errors.As(err, &apiErr) {
			return LendingPosition{}, apiErr
		}
		return LendingPosition{}, mapChainAPIError(err)
	}
	result.Block = head.Number
	if result.History, err = a.reconcileLendingHistory(ctx, rt, ws.Address, head.Number); err != nil {
		return LendingPosition{}, err
	}
	return result, nil
}

// reconcileLendingHistory settles every submitted action from its verified
// receipt and returns the owner's history.
func (a *API) reconcileLendingHistory(ctx context.Context, rt *chainRuntime, owner core.Address, head uint64) ([]store.LendingActivity, error) {
	history, err := a.store.LendingHistory(ctx, owner.Checksum())
	if err != nil {
		return nil, err
	}
	for i, x := range history {
		if x.Status != "submitted" {
			continue
		}
		status, err := a.reconcileLending(ctx, rt, owner, x, head)
		if err != nil {
			return nil, err
		}
		if status != x.Status {
			if _, err := a.store.UpdateLending(ctx, x.Operation, x.Status, status, x.Hash); err != nil {
				return nil, err
			}
			history[i].Status = status
		}
	}
	return history, nil
}

// reconcilePendingLending runs in the background engine: it opens the chain
// only when the wallet has a submitted lending action.
func (a *API) reconcilePendingLending(ctx context.Context, owner core.Address) error {
	history, err := a.store.LendingHistory(ctx, owner.Checksum())
	if err != nil {
		return err
	}
	pending := false
	for _, x := range history {
		pending = pending || x.Status == "submitted"
	}
	if !pending {
		return nil
	}
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return err
	}
	defer rt.close()
	head, err := rt.reader.RunPass(ctx, func(context.Context, *read.ReadPass) error { return nil })
	if err != nil {
		return err
	}
	before := map[string]string{}
	for _, x := range history {
		before[x.Operation] = x.Status
	}
	after, err := a.reconcileLendingHistory(ctx, rt, owner, head.Number)
	if err != nil {
		return err
	}
	for _, x := range after {
		if before[x.Operation] != x.Status && a.notifier != nil {
			a.notifier.Notify(Notice{Kind: "lending.updated", Payload: struct{}{}})
			break
		}
	}
	return nil
}

func lendingBalance(ctx context.Context, p *read.ReadPass, token, owner core.Address) (*big.Int, error) {
	data := append([]byte{0x70, 0xa0, 0x82, 0x31}, make([]byte, 12)...)
	data = append(data, owner[:]...)
	out, err := p.CallContract(ctx, token, data)
	if err != nil {
		return nil, err
	}
	if len(out) != 32 {
		return nil, NewError("invalid_balance", "The reserve returned an invalid balance.")
	}
	return new(big.Int).SetBytes(out), nil
}

// verifyLendingReserve checks on chain that the aToken still belongs to the
// pinned underlying and pool.
func verifyLendingReserve(market lending.Market) func(context.Context, *read.ReadPass) error {
	return func(ctx context.Context, p *read.ReadPass) error {
		for _, check := range []struct {
			selector []byte
			expected core.Address
		}{
			{[]byte{0xb1, 0x6a, 0x19, 0xde}, market.Underlying}, {[]byte{0x75, 0x35, 0xd2, 0x46}, market.Pool},
		} {
			data, err := p.CallContract(ctx, market.Receipt, check.selector)
			if err != nil {
				return err
			}
			if !bytes.Equal(data, append(make([]byte, 12), check.expected[:]...)) {
				return NewError("reserve_changed", "The lending reserve could not be verified.")
			}
		}
		return nil
	}
}
