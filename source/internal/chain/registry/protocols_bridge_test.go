package registry

import (
	"errors"
	"strings"
	"testing"

	"accesslayer/internal/core"
)

// The bridge and CCTP sections hold the values that internal/xchain and internal/cctp
// kept as Go constants before Proposals DA-109 and DA-110 moved them here.
const (
	bridgesSection = `"canonical_bridges": {
    "base_sepolia": {"l1_standard_bridge": "0xfd0Bf71F60660E2f608ed56e1659C450eB113120", "optimism_portal": "0x49f53e41452C74589E85cA1677426Ba426459e85", "l1_cross_domain_messenger": "0xC34855F4De64F1840e5686e64278da901e261f20"},
    "op_sepolia": {"l1_standard_bridge": "0xFBb0621E0B23b5478B630BD55a5f21f67730B0F1", "optimism_portal": "0x16Fc5058F25648194471939df75CF27A2fdC48BC", "l1_cross_domain_messenger": "0x58Cc85b8D04EA49cC6DBd3CbFFd00B4B8D6cb3ef"},
    "arbitrum_sepolia": {"inbox": "0xaAe29B0366299461418F5324a79Afc425BE5ae21", "bridge": "0x38f918D0E9F1b721EDaA41302E399fa1B79333a9"}
  },`
	cctpSection = `"cctp": {"token_messenger": "0x8FE6B999Dc680CcFDD5Bf7EB0974218be2542DAA", "usdc": "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238"},`
)

func TestEmbeddedSepoliaPinsBridgesAndCCTP(t *testing.T) {
	p, err := LoadProtocols(core.Sepolia)
	if err != nil {
		t.Fatal(err)
	}
	if p.Bridges == nil || p.CCTP == nil {
		t.Fatal("the Sepolia list has no canonical_bridges or cctp section")
	}
	b := p.Bridges
	for want, got := range map[string]core.Address{
		"0xfd0Bf71F60660E2f608ed56e1659C450eB113120": b.BaseSepolia.StandardBridge,
		"0x49f53e41452C74589E85cA1677426Ba426459e85": b.BaseSepolia.Portal,
		"0xC34855F4De64F1840e5686e64278da901e261f20": b.BaseSepolia.Messenger,
		"0xFBb0621E0B23b5478B630BD55a5f21f67730B0F1": b.OPSepolia.StandardBridge,
		"0x16Fc5058F25648194471939df75CF27A2fdC48BC": b.OPSepolia.Portal,
		"0x58Cc85b8D04EA49cC6DBd3CbFFd00B4B8D6cb3ef": b.OPSepolia.Messenger,
		"0xaAe29B0366299461418F5324a79Afc425BE5ae21": b.ArbitrumSepolia.Inbox,
		"0x38f918D0E9F1b721EDaA41302E399fa1B79333a9": b.ArbitrumSepolia.Bridge,
		"0x8FE6B999Dc680CcFDD5Bf7EB0974218be2542DAA": p.CCTP.TokenMessenger,
		"0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238": p.CCTP.USDC,
	} {
		if got.Checksum() != want {
			t.Errorf("pinned %s, want %s", got.Checksum(), want)
		}
	}
	for addr, role := range map[core.Address]Role{
		b.BaseSepolia.StandardBridge: RoleCanonicalBridge, b.OPSepolia.StandardBridge: RoleCanonicalBridge,
		b.ArbitrumSepolia.Inbox: RoleArbitrumInbox, p.CCTP.TokenMessenger: RoleCCTPMessenger,
	} {
		if got, ok := p.Role(addr); !ok || got != role {
			t.Errorf("Role(%s) = %q, want %q", addr.Checksum(), got, role)
		}
	}
	for _, a := range []core.Address{b.BaseSepolia.Portal, b.OPSepolia.Messenger, b.ArbitrumSepolia.Bridge} {
		if _, ok := p.Role(a); ok {
			t.Errorf("%s is not a call target but has a role", a.Checksum())
		}
		if !p.IsProtocolContract(a) {
			t.Errorf("%s is not a protocol contract", a.Checksum())
		}
	}
	for dest, want := range map[uint64]string{BaseSepolia: "Base Sepolia bridge", OPSepolia: "OP Sepolia bridge", ArbitrumSepolia: "Arbitrum Sepolia Inbox"} {
		target, ok := b.DepositTarget(dest)
		if got, named := p.Venue(target); !ok || !named || got != want {
			t.Errorf("Venue of destination %d = %q, want %q", dest, got, want)
		}
		if got, ok := p.BridgeDestination(target); !ok || got != dest {
			t.Errorf("BridgeDestination = %d, want %d", got, dest)
		}
	}
	if name, ok := p.Spender(p.CCTP.TokenMessenger); !ok || name != SpenderCCTP {
		t.Fatalf("Spender(TokenMessenger) = %q", name)
	}
	if p.IsProtocolContract(p.CCTP.USDC) {
		t.Fatal("the CCTP USDC is a listed token, not a protocol contract")
	}
	if _, ok := b.DepositTarget(uint64(core.Sepolia)); ok {
		t.Fatal("Sepolia is not a bridge destination")
	}
}

func TestBridgeAndCCTPSectionsAreSepoliaOnly(t *testing.T) {
	base := fixtureProtocolsJSON(t, core.Anvil)
	anchor := `"ens_universal_resolver"`
	for name, section := range map[string]string{"canonical_bridges": bridgesSection, "cctp": cctpSection} {
		doc := strings.Replace(base, anchor, section+anchor, 1)
		_, err := parseProtocols([]byte(doc), fixtureTokens(t, core.Anvil))
		if !errors.Is(err, ErrInvalidProtocols) || !strings.Contains(err.Error(), name+" is allowed on chain 11155111 only") {
			t.Errorf("%s on 31337: err = %v", name, err)
		}
	}
}

func TestParseProtocolsRejectsInvalidBridgeSections(t *testing.T) {
	tokens := fixtureTokens(t, core.Sepolia)
	base := fixtureProtocolsJSON(t, core.Sepolia)
	anchor := `"ens_universal_resolver"`
	with := func(section string) string { return strings.Replace(base, anchor, section+anchor, 1) }
	if _, err := parseProtocols([]byte(with(bridgesSection+cctpSection)), tokens); err != nil {
		t.Fatalf("valid sections: %v", err)
	}
	for name, tc := range map[string]struct{ doc, want string }{
		"missing destination": {with(`"canonical_bridges": {"base_sepolia": {"l1_standard_bridge": "0xfd0Bf71F60660E2f608ed56e1659C450eB113120", "optimism_portal": "0x49f53e41452C74589E85cA1677426Ba426459e85", "l1_cross_domain_messenger": "0xC34855F4De64F1840e5686e64278da901e261f20"}},`), "needs base_sepolia"},
		"unknown field":       {with(strings.Replace(cctpSection, `"usdc"`, `"usdt": "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238", "usdc"`, 1)), "unknown field"},
		"lowercase address":   {with(strings.Replace(cctpSection, "0x8FE6B999Dc680CcFDD5Bf7EB0974218be2542DAA", "0x8fe6b999dc680ccfdd5bf7eb0974218be2542daa", 1)), "invalid EIP-55 address for cctp.token_messenger"},
		"duplicate address":   {with(strings.Replace(bridgesSection, "0x38f918D0E9F1b721EDaA41302E399fa1B79333a9", "0xaAe29B0366299461418F5324a79Afc425BE5ae21", 1)), "duplicate address for canonical_bridges.arbitrum_sepolia.bridge"},
		"usdc not listed":     {with(strings.Replace(cctpSection, "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238", "0x8FE6B999Dc680CcFDD5Bf7EB0974218be2542DAA", 1)), "duplicate address for cctp.usdc"},
		"bridge is a token":   {with(strings.Replace(bridgesSection, "0xfd0Bf71F60660E2f608ed56e1659C450eB113120", "0x1c7D4B196Cb0C7B01d743Fbc6116a902379C7238", 1)), "is a listed token"},
		"messenger is weth":   {with(strings.Replace(cctpSection, "0x8FE6B999Dc680CcFDD5Bf7EB0974218be2542DAA", "0xfFf9976782d46CC05630D1f6eBAb18b2324d6B14", 1)), "duplicate address for cctp.token_messenger"},
	} {
		_, err := parseProtocols([]byte(tc.doc), tokens)
		if !errors.Is(err, ErrInvalidProtocols) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
}
