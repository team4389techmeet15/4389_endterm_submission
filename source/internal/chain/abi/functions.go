package abi

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Function is one function of a verified ABI.
type Function struct {
	Name string
	// Signature is the canonical signature, such as submit(address) or
	// deposit((uint256,address),bytes32).
	Signature  string
	Selector   [4]byte
	Mutability string
	Inputs     []Param
}

// Param is one input of a function, with the name the ABI gives it.
type Param struct {
	Name string
	Type string
}

// View reports whether the function only reads state.
func (f Function) View() bool { return f.Mutability == "view" || f.Mutability == "pure" }

// Payable reports whether the function accepts ETH.
func (f Function) Payable() bool { return f.Mutability == "payable" }

type abiParam struct {
	Name       string     `json:"name"`
	Type       string     `json:"type"`
	Components []abiParam `json:"components"`
}

type abiEntry struct {
	Type            string     `json:"type"`
	Name            string     `json:"name"`
	Inputs          []abiParam `json:"inputs"`
	StateMutability string     `json:"stateMutability"`
}

var (
	identRe    = regexp.MustCompile(`^[A-Za-z_$][A-Za-z0-9_$]{0,63}$`)
	abiTypeRe  = regexp.MustCompile(`^(address|bool|string|bytes([1-9]|[12][0-9]|3[0-2])?|u?int(8|16|24|32|40|48|56|64|72|80|88|96|104|112|120|128|136|144|152|160|168|176|184|192|200|208|216|224|232|240|248|256)?|tuple)((\[[0-9]{0,6}\])*)$`)
	mutability = map[string]bool{"pure": true, "view": true, "nonpayable": true, "payable": true}
)

// maxABIFunctions bounds the functions of one ABI.
const maxABIFunctions = 512

// Functions lists the functions of an ABI in its order. It refuses an ABI it cannot read
// exactly, so a selector Go shows is always the selector of the signature it names.
func Functions(raw json.RawMessage) ([]Function, error) {
	var entries []abiEntry
	if err := json.Unmarshal(raw, &entries); err != nil {
		return nil, fmt.Errorf("abi: %w", err)
	}
	var out []Function
	seen := map[[4]byte]bool{}
	for _, e := range entries {
		if e.Type != "function" {
			continue
		}
		if !identRe.MatchString(e.Name) || !mutability[e.StateMutability] {
			return nil, fmt.Errorf("abi: bad function %q", e.Name)
		}
		types := make([]string, len(e.Inputs))
		params := make([]Param, len(e.Inputs))
		for i, in := range e.Inputs {
			// Parameter names reach the model and the card, so they are plain identifiers.
			if in.Name != "" && !identRe.MatchString(in.Name) {
				return nil, fmt.Errorf("abi: %s: bad parameter name", e.Name)
			}
			t, err := canonicalType(in, 0)
			if err != nil {
				return nil, fmt.Errorf("abi: %s: %w", e.Name, err)
			}
			types[i], params[i] = t, Param{Name: in.Name, Type: t}
		}
		sig := e.Name + "(" + strings.Join(types, ",") + ")"
		var sel [4]byte
		h := keccak([]byte(sig))
		copy(sel[:], h[:4])
		if seen[sel] {
			return nil, fmt.Errorf("abi: two functions share the selector of %s", sig)
		}
		seen[sel] = true
		out = append(out, Function{Name: e.Name, Signature: sig, Selector: sel, Mutability: e.StateMutability, Inputs: params})
		if len(out) > maxABIFunctions {
			return nil, errors.New("abi: too many functions")
		}
	}
	return out, nil
}

// canonicalType writes a parameter type as the signature has it: a tuple becomes the list of
// its component types in parentheses, followed by its array suffixes.
func canonicalType(p abiParam, depth int) (string, error) {
	m := abiTypeRe.FindStringSubmatch(p.Type)
	if m == nil || depth > 8 {
		return "", fmt.Errorf("unsupported type %q", p.Type)
	}
	base, suffix := m[1], m[len(m)-2]
	if base != "tuple" {
		if len(p.Components) != 0 {
			return "", fmt.Errorf("type %q has components", p.Type)
		}
		switch base {
		case "uint":
			base = "uint256"
		case "int":
			base = "int256"
		}
		return base + suffix, nil
	}
	if len(p.Components) == 0 {
		return "", errors.New("a tuple without components")
	}
	parts := make([]string, len(p.Components))
	for i, c := range p.Components {
		t, err := canonicalType(c, depth+1)
		if err != nil {
			return "", err
		}
		parts[i] = t
	}
	return "(" + strings.Join(parts, ",") + ")" + suffix, nil
}
