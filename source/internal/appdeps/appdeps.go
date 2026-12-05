// Package appdeps builds the platform-neutral dependencies of app.API that every shell
// shares: the chain reader, the privacy input guard and the storage error summary. The
// macOS and Linux desktop (cmd/desktop) and the mobile core (cmd/mobile) both use it, so
// the privacy guard is wired the same way on every platform.
package appdeps

import (
	"context"
	"errors"
	"time"

	"accesslayer/internal/app"
	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/egress"
	"accesslayer/internal/privacy/guard"
	"accesslayer/internal/store"
)

// ChainReader is internal/chain/read behind app.ChainReader.
func ChainReader() app.ChainReader { return chainReaderAdapter{svc: read.NewService()} }

// InputGuard is the privacy input guard. st may be nil when storage did not open; then no
// address or transaction counts as the user's own.
func InputGuard(lifetime context.Context, st *store.Store) app.InputGuard {
	return inputGuardAdapter{
		g: guard.New(guard.Config{
			KnownAddress: func(addr core.Address) bool {
				if st == nil {
					return false
				}
				qCtx, cancel := context.WithTimeout(lifetime, 200*time.Millisecond)
				defer cancel()
				// No row (nil, nil) means no wallet is set, so nothing is the user's own.
				ws, err := st.GetWalletState(qCtx)
				if err != nil || ws == nil {
					return false
				}
				return ws.Address == addr
			},
			KnownLocalTx: func(txHash string) bool {
				if st == nil {
					return false
				}
				qCtx, cancel := context.WithTimeout(lifetime, 200*time.Millisecond)
				defer cancel()
				ok, err := st.KnownReceiptTxHash(qCtx, txHash)
				return err == nil && ok
			},
		}),
	}
}

// StorageOpenReason is the safe summary the UI shows when the local database does not open.
func StorageOpenReason(err error) string {
	switch {
	case errors.Is(err, store.ErrUnsupportedSettingsVersion):
		return "This data was saved by a newer version of Access Layer. Install that version to open it."
	case errors.Is(err, store.ErrUnsafePath):
		return "The data folder failed a safety check (a link or unexpected file type). Access Layer did not open it."
	default:
		return "Access Layer could not open its local database."
	}
}

// chainReaderAdapter wires internal/chain/read into app.ChainReader without coupling chain packages to internal/app.
type chainReaderAdapter struct {
	svc *read.Service
}

var _ app.ChainReader = chainReaderAdapter{}
var _ app.LightClientChainReader = chainReaderAdapter{}
var _ app.HeadReader = chainReaderAdapter{}

func (c chainReaderAdapter) ProbeRPC(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID) (app.RPCProbeResult, error) {
	return c.ProbeRPCWithOptions(ctx, ep, expectedChain, false)
}

func (c chainReaderAdapter) ProbeRPCWithOptions(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID, lightClient bool) (app.RPCProbeResult, error) {
	res, err := c.svc.ProbeRPCWithOptions(ctx, ep, expectedChain, lightClient)
	if err != nil {
		return app.RPCProbeResult{}, err
	}
	return app.RPCProbeResult{
		ChainID:             res.ChainID,
		BlockNumber:         res.BlockNumber,
		BlockHash:           res.BlockHash,
		BlockTimeUnix:       res.BlockTimeUnix,
		EIP1898OK:           res.EIP1898OK,
		LightClientFallback: res.LightClientFallback,
	}, nil
}

func (c chainReaderAdapter) ReadBalance(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID, addr core.Address) (app.BalanceResult, error) {
	return c.ReadBalanceWithOptions(ctx, ep, expectedChain, addr, false)
}

func (c chainReaderAdapter) ReadBalanceWithOptions(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID, addr core.Address, lightClient bool) (app.BalanceResult, error) {
	obs, err := c.svc.ReadBalanceWithOptions(ctx, ep, expectedChain, addr, lightClient)
	if err != nil {
		return app.BalanceResult{}, err
	}
	return app.BalanceResult{
		Address:       obs.Address.Checksum(),
		ChainID:       obs.ChainID,
		Wei:           obs.Wei.String(),
		FormattedETH:  obs.FormattedETH,
		BlockNumber:   obs.BlockNumber,
		BlockHash:     obs.BlockHash,
		BlockTimeUnix: obs.BlockTimeUnix,
		HeaderAgeSec:  obs.HeaderAgeSec,
		SourceLabel:   obs.SourceLabel,
	}, nil
}

// ReadHead reads the latest chain header.
func (c chainReaderAdapter) ReadHead(ctx context.Context, ep *egress.RPCEndpoint, expectedChain core.ChainID) (app.ChainHead, error) {
	head, err := c.svc.ReadHead(ctx, ep, expectedChain)
	if err != nil {
		return app.ChainHead{}, err
	}
	return app.ChainHead{
		ChainID:       expectedChain,
		BlockNumber:   head.Number,
		BlockTimeUnix: head.TimeUnix,
		BaseFeeWei:    head.BaseFeeString(),
	}, nil
}

// inputGuardAdapter wires internal/privacy/guard into app.InputGuard without coupling privacy packages to internal/app.
type inputGuardAdapter struct {
	g *guard.Guard
}

var _ app.InputGuard = inputGuardAdapter{}

func (i inputGuardAdapter) CheckUserInput(ctx context.Context, text string) (app.GuardDecision, error) {
	dec, err := i.g.CheckUserInput(ctx, text)
	if err != nil {
		return app.GuardDecision{}, err
	}
	return app.GuardDecision{
		Blocked:  dec.Blocked,
		Category: dec.Category,
		Message:  dec.Message,
	}, nil
}

func (i inputGuardAdapter) SanitizeOutput(text string) string {
	return i.g.SanitizeOutput(text)
}
