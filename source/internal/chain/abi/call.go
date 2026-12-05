package abi

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"regexp"
	"strings"

	"accesslayer/internal/core"
	gabi "github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
)

// Encoding and decoding of view calls (DA-64). A caller passes each argument as text that it
// resolved itself: an address as 0x hex, an integer in decimal, a bool as true or false, and
// fixed bytes as 0x hex. Go encodes the call from the verified ABI, so a model never writes
// calldata.

var (
	// ErrNotView means the function can change state, so it is not read with eth_call.
	ErrNotView = errors.New("abi: the function is not a view function")
	// ErrNoFunction means the verified ABI holds no function of that name or signature, or
	// holds several of that name.
	ErrNoFunction = errors.New("abi: no such function")
	// ErrUnsupportedType means a parameter type this version does not read or write.
	ErrUnsupportedType = errors.New("abi: unsupported parameter type")
	// ErrBadArgument means an argument does not fit its parameter type.
	ErrBadArgument = errors.New("abi: argument does not fit its type")
)

var (
	addressTextRe = regexp.MustCompile(`^0x[0-9a-fA-F]{40}$`)
	integerTextRe = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,77})$`)
)

// Output is one decoded return value. Exactly one of the value fields is set.
type Output struct {
	Name, Type string
	Address    *core.Address
	Int        *big.Int
	Bool       *bool
	Bytes      []byte
	Text       *string
}

// View finds the view function name (or the exact signature) in a verified ABI.
func View(raw json.RawMessage, name string) (Function, error) {
	fns, err := Functions(raw)
	if err != nil {
		return Function{}, err
	}
	var found []Function
	for _, f := range fns {
		if f.Signature == name || f.Name == name {
			found = append(found, f)
		}
	}
	if len(found) != 1 {
		return Function{}, fmt.Errorf("%w: %d functions match %q", ErrNoFunction, len(found), name)
	}
	if !found[0].View() {
		return Function{}, ErrNotView
	}
	return found[0], nil
}

// method returns the go-ethereum method of a function found by View.
func method(raw json.RawMessage, fn Function) (gabi.Method, error) {
	parsed, err := gabi.JSON(strings.NewReader(string(raw)))
	if err != nil {
		return gabi.Method{}, fmt.Errorf("abi: %w", err)
	}
	for _, m := range parsed.Methods {
		if m.Sig == fn.Signature {
			return m, nil
		}
	}
	return gabi.Method{}, fmt.Errorf("%w: %s", ErrNoFunction, fn.Signature)
}

// EncodeView encodes a call of fn with args, one text per input.
func EncodeView(raw json.RawMessage, fn Function, args []string) ([]byte, error) {
	m, err := method(raw, fn)
	if err != nil {
		return nil, err
	}
	if len(args) != len(m.Inputs) {
		return nil, fmt.Errorf("%w: %s takes %d arguments, not %d", ErrBadArgument, fn.Signature, len(m.Inputs), len(args))
	}
	values := make([]any, len(args))
	for i, in := range m.Inputs {
		v, err := goValue(in.Type, args[i])
		if err != nil {
			return nil, fmt.Errorf("argument %d (%s): %w", i+1, in.Type.String(), err)
		}
		values[i] = v
	}
	packed, err := m.Inputs.Pack(values...)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBadArgument, err)
	}
	return append(append([]byte(nil), m.ID...), packed...), nil
}

// DecodeView decodes what a call of fn returned.
func DecodeView(raw json.RawMessage, fn Function, data []byte) ([]Output, error) {
	m, err := method(raw, fn)
	if err != nil {
		return nil, err
	}
	for _, out := range m.Outputs {
		if !scalar(out.Type) && out.Type.T != gabi.StringTy {
			return nil, fmt.Errorf("%w: output %s", ErrUnsupportedType, out.Type.String())
		}
	}
	values, err := m.Outputs.Unpack(data)
	if err != nil {
		return nil, fmt.Errorf("abi: decode %s: %w", fn.Signature, err)
	}
	outs := make([]Output, len(values))
	for i, v := range values {
		arg := m.Outputs[i]
		o := Output{Type: arg.Type.String()}
		// Output names can reach callers outside data markers, so like function and
		// parameter names they must be plain identifiers; any other name is dropped (TOB-29).
		if identRe.MatchString(arg.Name) {
			o.Name = arg.Name
		}
		rv := reflect.ValueOf(v)
		switch arg.Type.T {
		case gabi.AddressTy:
			a := core.Address(v.(common.Address))
			o.Address = &a
		case gabi.BoolTy:
			b := v.(bool)
			o.Bool = &b
		case gabi.StringTy:
			s := v.(string)
			o.Text = &s
		case gabi.FixedBytesTy:
			b := make([]byte, rv.Len())
			reflect.Copy(reflect.ValueOf(b), rv)
			o.Bytes = b
		case gabi.UintTy, gabi.IntTy:
			switch n := v.(type) {
			case *big.Int:
				o.Int = new(big.Int).Set(n)
			default:
				if rv.CanUint() {
					o.Int = new(big.Int).SetUint64(rv.Uint())
				} else {
					o.Int = big.NewInt(rv.Int())
				}
			}
		}
		outs[i] = o
	}
	return outs, nil
}

func scalar(t gabi.Type) bool {
	switch t.T {
	case gabi.AddressTy, gabi.BoolTy, gabi.UintTy, gabi.IntTy, gabi.FixedBytesTy:
		return true
	}
	return false
}

// goValue converts text to the Go value go-ethereum packs for type t.
func goValue(t gabi.Type, s string) (any, error) {
	switch t.T {
	case gabi.AddressTy:
		if !addressTextRe.MatchString(s) {
			return nil, ErrBadArgument
		}
		return common.HexToAddress(s), nil
	case gabi.BoolTy:
		switch s {
		case "true":
			return true, nil
		case "false":
			return false, nil
		}
		return nil, ErrBadArgument
	case gabi.UintTy, gabi.IntTy:
		if !integerTextRe.MatchString(s) {
			return nil, ErrBadArgument
		}
		n, _ := new(big.Int).SetString(s, 10)
		lo, hi := new(big.Int), new(big.Int).Lsh(big.NewInt(1), uint(t.Size))
		if t.T == gabi.IntTy {
			hi.Rsh(hi, 1)
			lo.Neg(hi)
		}
		if n.Cmp(lo) < 0 || n.Cmp(hi) >= 0 {
			return nil, ErrBadArgument
		}
		// go-ethereum packs 8, 16, 32 and 64 bits as Go integers and every other size as *big.Int.
		rt := t.GetType()
		if rt == reflect.TypeOf((*big.Int)(nil)) {
			return n, nil
		}
		v := reflect.New(rt).Elem()
		if t.T == gabi.UintTy {
			v.SetUint(n.Uint64())
		} else {
			v.SetInt(n.Int64())
		}
		return v.Interface(), nil
	case gabi.FixedBytesTy:
		b, err := hex.DecodeString(strings.TrimPrefix(s, "0x"))
		if err != nil || !strings.HasPrefix(s, "0x") || len(b) != t.Size {
			return nil, ErrBadArgument
		}
		v := reflect.New(t.GetType()).Elem()
		reflect.Copy(v, reflect.ValueOf(b))
		return v.Interface(), nil
	}
	return nil, fmt.Errorf("%w: %s", ErrUnsupportedType, t.String())
}
