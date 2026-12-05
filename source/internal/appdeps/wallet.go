package appdeps

import (
	"context"

	"accesslayer/internal/app"
	"accesslayer/internal/core"
	"accesslayer/internal/walletbridge"
)

// WalletBridge is the wallet bridge behind app.WalletBridge.
func WalletBridge(b *walletbridge.Bridge) app.WalletBridge { return bridgeAdapter{b: b} }

// WalletRecorder records each checked wallet bridge result in the app: an action's result
// through RecordWalletAction, and every other through the bridge recorder. It is
// walletbridge.Config.OnResult once the API exists.
func WalletRecorder(api *app.API) func(context.Context, walletbridge.Result) error {
	recordWallet := app.NewBridgeRecorder(api)
	return func(ctx context.Context, res walletbridge.Result) error {
		if handled, err := app.RecordWalletAction(ctx, api, res); handled {
			return err
		}
		return recordWallet(ctx, toAppWalletResult(res))
	}
}

// bridgeAdapter implements app.WalletBridge over the loopback bridge.
type bridgeAdapter struct{ b *walletbridge.Bridge }

var _ app.WalletBridge = bridgeAdapter{}

func (a bridgeAdapter) Available() bool           { return a.b.Available() }
func (a bridgeAdapter) UnavailableReason() string { return a.b.UnavailableReason() }
func (a bridgeAdapter) Cancel(ctx context.Context) error {
	return a.b.Cancel(ctx)
}

func (a bridgeAdapter) StartConnect(ctx context.Context, browserBundleID string) (app.WalletOperationInfo, error) {
	op, err := a.b.StartConnect(ctx, browserBundleID)
	return toOperationInfo(op), err
}

func (a bridgeAdapter) StartSwitch(ctx context.Context, browserBundleID string, target core.ChainID, localRPC string) (app.WalletOperationInfo, error) {
	op, err := a.b.StartSwitch(ctx, browserBundleID, target, localRPC)
	return toOperationInfo(op), err
}

func (a bridgeAdapter) ActiveOperation() *app.WalletOperationInfo {
	op := a.b.ActiveOperation()
	if op == nil {
		return nil
	}
	info := toOperationInfo(*op)
	return &info
}

func toOperationInfo(op walletbridge.Operation) app.WalletOperationInfo {
	if op.OperationID == "" {
		return app.WalletOperationInfo{}
	}
	return app.WalletOperationInfo{
		OperationID:   op.OperationID,
		Kind:          string(op.Kind),
		MatchingCode:  op.MatchingCode,
		TargetChainID: uint64(op.TargetChainID),
		ExpiresAtMs:   op.ExpiresAt.UnixMilli(),
	}
}

func toAppWalletResult(res walletbridge.Result) app.WalletBridgeResult {
	out := app.WalletBridgeResult{
		OperationID:   res.OperationID,
		Kind:          string(res.Kind),
		Status:        string(res.Status),
		TargetChainID: uint64(res.TargetChainID),
		ProviderName:  res.ProviderName,
		ErrorCode:     res.ErrorCode,
	}
	if res.HasAddress {
		addr := res.Address
		out.Address = &addr
	}
	if res.HasChainID {
		out.ChainID = uint64(res.ChainID)
	}
	return out
}
