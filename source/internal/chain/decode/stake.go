package decode

import (
	"fmt"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
)

// decodeWstETHWrap accepts wstETH.wrap(amount) with no value. The calldata names no token,
// so the decoder takes the stETH that wrap spends from the targets.
func decodeWstETHWrap(p chain.Payload, t Targets) (DefiCall, error) {
	if !p.Value.IsZero() {
		return DefiCall{}, malformed("wsteth_wrap must not carry value")
	}
	if len(p.Data) != 4+wordSize {
		return DefiCall{}, malformed(fmt.Sprintf("wsteth_wrap expects %d argument bytes, got %d", wordSize, len(p.Data)-4))
	}
	steth, ok := t.Pinned(registry.RoleStETH)
	if !ok {
		return DefiCall{}, fmt.Errorf("%w: no pinned stETH for wrap", ErrUnknownCall)
	}
	args := defiArgs{b: p.Data[4:]}
	c := DefiCall{Kind: KindWstETHWrap, Target: p.To, Token: steth}
	c.Amount = args.amount(0)
	if args.err != nil {
		return DefiCall{}, args.err
	}
	return c, nil
}
