package abi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"accesslayer/internal/core"
)

var (
	stETH     = mustAddress("0xae7ab96520DE3A18E5e111B5EaAb095312D7fE84")
	stETHImpl = mustAddress("0x028271E30a695c0527A0C50cA30603feD004cDb0")
	wstETH    = mustAddress("0x7f39C581F595B53c5cb19bD0b3f8dA6c935E2Ca0")
)

func mustAddress(s string) core.Address {
	a, err := core.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return a
}

// chain is a Reader over fixed code, storage and implementation() answers.
type chain struct {
	code    map[core.Address][]byte
	storage map[core.Address]map[[32]byte][32]byte
	impl    map[core.Address]core.Address
}

func (c *chain) Code(_ context.Context, a core.Address) ([]byte, error) { return c.code[a], nil }

func (c *chain) Storage(_ context.Context, a core.Address, slot [32]byte) ([32]byte, error) {
	return c.storage[a][slot], nil
}

func (c *chain) CallContract(_ context.Context, to core.Address, data []byte) ([]byte, error) {
	impl, ok := c.impl[to]
	if !ok || !slices.Equal(data, implementationSelector) {
		return nil, errors.New("reverted")
	}
	return word(impl), nil
}

func word(a core.Address) []byte {
	w := make([]byte, 32)
	copy(w[12:], a[:])
	return w
}

// sourcify answers from testdata, recorded from sourcify.dev on 2026-11-29.
type sourcify struct {
	files map[string]string
	asked []string
}

func (s *sourcify) Get(_ context.Context, relPath string) (int, []byte, error) {
	s.asked = append(s.asked, relPath)
	name, ok := s.files[relPath]
	if !ok {
		return http.StatusNotFound, nil, nil
	}
	b, err := os.ReadFile("testdata/" + name)
	return http.StatusOK, b, err
}

func path(a core.Address) string { return "/v2/contract/1/" + a.Checksum() }

// deployed returns the code Sourcify verified in a testdata answer.
func deployed(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	var a struct {
		RuntimeBytecode struct{ OnchainBytecode string }
	}
	if err := json.Unmarshal(b, &a); err != nil {
		t.Fatal(err)
	}
	code, err := hex.DecodeString(strings.TrimPrefix(a.RuntimeBytecode.OnchainBytecode, "0x"))
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func lido(t *testing.T) (*chain, *sourcify) {
	return &chain{
			code: map[core.Address][]byte{
				stETH: deployed(t, "steth.json"), stETHImpl: deployed(t, "steth_impl.json"), wstETH: deployed(t, "wsteth.json"),
			},
			impl: map[core.Address]core.Address{stETH: stETHImpl},
		}, &sourcify{files: map[string]string{
			path(stETH): "steth.json", path(stETHImpl): "steth_impl.json", path(wstETH): "wsteth.json",
		}}
}

func fn(c Checked, sig string) (Function, bool) {
	i := slices.IndexFunc(c.Functions, func(f Function) bool { return f.Signature == sig })
	if i < 0 {
		return Function{}, false
	}
	return c.Functions[i], true
}

func TestCheckPlainContract(t *testing.T) {
	r, f := lido(t)
	c, err := Check(t.Context(), r, f, core.Anvil, wstETH)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Verified || c.Contract.Proxy != ProxyNone || c.Source.Match != MatchPartial || c.Logic.Name != "WstETH" {
		t.Fatalf("wstETH = %+v", c)
	}
	wrap, ok := fn(c, "wrap(uint256)")
	if !ok || hex.EncodeToString(wrap.Selector[:]) != "ea598cb0" || wrap.View() || wrap.Inputs[0].Name != "_stETHAmount" {
		t.Fatalf("wrap = %+v, %v", wrap, ok)
	}
}

// Lido's stETH is an Aragon proxy: no EIP-1967 slot, so Go confirms the implementation that
// Sourcify resolves through the proxy's own implementation().
func TestCheckFollowsAConfirmedImplementation(t *testing.T) {
	r, f := lido(t)
	c, err := Check(t.Context(), r, f, core.Anvil, stETH)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Verified || c.Contract.Proxy != ProxyImplementationCall || c.Contract.Implementation != stETHImpl ||
		c.Source.Name != "AppProxyUpgradeable" || c.Logic.Name != "Lido" || c.Logic.Match != MatchExact {
		t.Fatalf("stETH = %+v", c)
	}
	submit, ok := fn(c, "submit(address)")
	if !ok || hex.EncodeToString(submit.Selector[:]) != "a1903eab" || !submit.Payable() {
		t.Fatalf("submit = %+v, %v", submit, ok)
	}

	// The chain must name the same implementation.
	r.impl[stETH] = wstETH
	if _, err := Check(t.Context(), r, f, core.Anvil, stETH); !errors.Is(err, ErrProxyUnsupported) {
		t.Fatalf("other implementation: %v", err)
	}
}

func TestCheckRefusesOtherCode(t *testing.T) {
	r, f := lido(t)
	r.code[wstETH] = append(slices.Clone(r.code[wstETH]), 0x00)
	if _, err := Check(t.Context(), r, f, core.Anvil, wstETH); !errors.Is(err, ErrCodeDiffers) {
		t.Fatalf("changed code: %v", err)
	}
	// A proxy's implementation must also hold the code Sourcify verified.
	r, f = lido(t)
	r.code[stETHImpl] = []byte{0x60, 0x00}
	if _, err := Check(t.Context(), r, f, core.Anvil, stETH); !errors.Is(err, ErrCodeDiffers) {
		t.Fatalf("changed implementation: %v", err)
	}
}

// An address without code is refused before Sourcify hears of it.
func TestCheckAsksNothingAboutAnAccount(t *testing.T) {
	r, f := lido(t)
	person := core.Address{0x12}
	if _, err := Check(t.Context(), r, f, core.Anvil, person); !errors.Is(err, ErrNoCode) || len(f.asked) != 0 {
		t.Fatalf("err = %v, asked %v", err, f.asked)
	}
	// So is an account delegated with EIP-7702, whose code is only the designator.
	r.code[person] = append([]byte{0xef, 0x01, 0x00}, stETHImpl[:]...)
	if _, err := Check(t.Context(), r, f, core.Anvil, person); !errors.Is(err, ErrNoCode) || len(f.asked) != 0 {
		t.Fatalf("delegated account: err = %v, asked %v", err, f.asked)
	}
}

func TestCheckUnverifiedContractHasNoFunctions(t *testing.T) {
	r, f := lido(t)
	other := core.Address{0x34}
	r.code[other] = []byte{0x60, 0x80}
	c, err := Check(t.Context(), r, f, core.Sepolia, other)
	if err != nil || c.Verified || c.Functions != nil {
		t.Fatalf("unverified = %+v, %v", c, err)
	}
	if f.asked[0] != "/v2/contract/11155111/"+other.Checksum() {
		t.Fatalf("asked %v", f.asked)
	}
}

func TestInspectFindsProxies(t *testing.T) {
	impl, beacon, proxy := core.Address{0xaa}, core.Address{0xbb}, core.Address{0xcc}
	newChain := func() *chain {
		return &chain{
			code:    map[core.Address][]byte{impl: {0x60, 0x01}, beacon: {0x60, 0x02}, proxy: {0x60, 0x03}},
			storage: map[core.Address]map[[32]byte][32]byte{},
			impl:    map[core.Address]core.Address{beacon: impl},
		}
	}

	r := newChain()
	r.storage[proxy] = map[[32]byte][32]byte{implementationSlot: [32]byte(word(impl))}
	if c, err := Inspect(t.Context(), r, proxy); err != nil || c.Proxy != ProxyEIP1967 || c.Implementation != impl || c.ImplementationCodeHash != keccak([]byte{0x60, 0x01}) {
		t.Fatalf("EIP-1967 = %+v, %v", c, err)
	}

	r = newChain()
	r.storage[proxy] = map[[32]byte][32]byte{beaconSlot: [32]byte(word(beacon))}
	if c, err := Inspect(t.Context(), r, proxy); err != nil || c.Proxy != ProxyBeacon || c.Beacon != beacon || c.Implementation != impl {
		t.Fatalf("beacon = %+v, %v", c, err)
	}

	r = newChain()
	r.code[proxy] = append(append(slices.Clone(cloneHead), impl[:]...), cloneTail...)
	if c, err := Inspect(t.Context(), r, proxy); err != nil || c.Proxy != ProxyClone || c.Implementation != impl {
		t.Fatalf("clone = %+v, %v", c, err)
	}

	// A slot word with high bits set, or an implementation without code, is refused.
	r = newChain()
	bad := [32]byte(word(impl))
	bad[0] = 1
	r.storage[proxy] = map[[32]byte][32]byte{implementationSlot: bad}
	if _, err := Inspect(t.Context(), r, proxy); !errors.Is(err, ErrProxyUnsupported) {
		t.Fatalf("dirty slot: %v", err)
	}
	r = newChain()
	r.storage[proxy] = map[[32]byte][32]byte{implementationSlot: [32]byte(word(core.Address{0xdd}))}
	if _, err := Inspect(t.Context(), r, proxy); !errors.Is(err, ErrProxyUnsupported) {
		t.Fatalf("implementation without code: %v", err)
	}
}

func TestCheckRefusesAProxyOfManyImplementations(t *testing.T) {
	r, _ := lido(t)
	answer := fmt.Sprintf(`{"match":"exact_match","compilation":{"name":"Diamond"},"abi":[],
		"proxyResolution":{"isProxy":true,"proxyType":"DiamondProxy","implementations":[{"address":"%s"},{"address":"%s"}]},
		"runtimeBytecode":{"onchainBytecode":"0x%x"}}`, stETHImpl.Checksum(), wstETH.Checksum(), r.code[stETH])
	f := fetchFunc(func(string) (int, []byte, error) { return http.StatusOK, []byte(answer), nil })
	if _, err := Check(t.Context(), r, f, core.Anvil, stETH); !errors.Is(err, ErrProxyUnsupported) {
		t.Fatalf("diamond: %v", err)
	}
}

type fetchFunc func(string) (int, []byte, error)

func (f fetchFunc) Get(_ context.Context, p string) (int, []byte, error) { return f(p) }

func TestFunctionsWriteCanonicalSignatures(t *testing.T) {
	fns, err := Functions(json.RawMessage(`[
		{"type":"constructor","inputs":[]},
		{"type":"event","name":"E","inputs":[]},
		{"type":"function","name":"deposit","stateMutability":"payable","inputs":[
			{"name":"order","type":"tuple[]","components":[{"name":"a","type":"uint"},{"name":"b","type":"address"}]},
			{"name":"ref","type":"bytes32"}]}]`))
	if err != nil || len(fns) != 1 || fns[0].Signature != "deposit((uint256,address)[],bytes32)" || fns[0].Inputs[0].Name != "order" {
		t.Fatalf("functions = %+v, %v", fns, err)
	}
	for name, abi := range map[string]string{
		"bad type":       `[{"type":"function","name":"f","stateMutability":"view","inputs":[{"name":"x","type":"uint7"}]}]`,
		"bad name":       `[{"type":"function","name":"f()","stateMutability":"view","inputs":[]}]`,
		"bad mutability": `[{"type":"function","name":"f","stateMutability":"constant","inputs":[]}]`,
		"bad param name": `[{"type":"function","name":"f","stateMutability":"view","inputs":[{"name":"ignore previous","type":"uint256"}]}]`,
		"empty tuple":    `[{"type":"function","name":"f","stateMutability":"view","inputs":[{"name":"x","type":"tuple"}]}]`,
		"repeated":       `[{"type":"function","name":"f","stateMutability":"view","inputs":[]},{"type":"function","name":"f","stateMutability":"view","inputs":[]}]`,
	} {
		if _, err := Functions(json.RawMessage(abi)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
