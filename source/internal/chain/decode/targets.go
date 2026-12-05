package decode

import (
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
)

// Targets tells DecodeCall what a call target is: a pinned contract with a role, a listed
// token, both (WETH, stETH and wstETH), or neither. Pinned returns the contract that holds
// a role, so a decoder can name a token that the calldata does not carry, such as the
// stETH that wstETH wrap spends. The wallet bridge cannot import the registry, so its
// caller passes a Targets value.
type Targets interface {
	Role(core.Address) (registry.Role, bool)
	IsToken(core.Address) bool
	Pinned(registry.Role) (core.Address, bool)
}

type pinnedTargets struct {
	protocols registry.Protocols
	tokens    registry.Registry
}

// NewTargets returns the targets of one chain: the roles of p and the tokens of tokens.
// Registries for two chains, or for a refused chain, give targets that know no address,
// so every call fails to decode.
func NewTargets(p registry.Protocols, tokens registry.Registry) Targets {
	if p.ChainID.Validate() != nil || p.ChainID != tokens.ChainID {
		return pinnedTargets{}
	}
	return pinnedTargets{protocols: p, tokens: tokens}
}

func (t pinnedTargets) Role(a core.Address) (registry.Role, bool) {
	if t.protocols.ChainID == 0 {
		return "", false
	}
	return t.protocols.Role(a)
}

func (t pinnedTargets) IsToken(a core.Address) bool {
	return t.protocols.ChainID != 0 && t.tokens.IsTokenContract(a)
}

func (t pinnedTargets) Pinned(role registry.Role) (core.Address, bool) {
	p := t.protocols
	var a core.Address
	switch {
	case p.ChainID == 0:
	case role == registry.RoleWETH:
		a = p.WETH
	case role == registry.RoleUniswapV3Router && p.UniswapV3 != nil:
		a = p.UniswapV3.Router02
	case role == registry.RoleUniswapV2Router && p.UniswapV2 != nil:
		a = p.UniswapV2.Router02
	case role == registry.RoleAavePool && p.Aave != nil:
		a = p.Aave.Pool
	case role == registry.RoleStETH && p.Lido != nil:
		a = p.Lido.StETH
	case role == registry.RoleWstETH && p.Lido != nil:
		a = p.Lido.WstETH
	case role == registry.RoleRocketDepositPool && p.RocketPool != nil:
		a = p.RocketPool.DepositPool
	case role == registry.RoleFlashDeployer && p.Flash != nil:
		a = p.Flash.Create2Deployer
	}
	return a, !a.IsZero()
}
