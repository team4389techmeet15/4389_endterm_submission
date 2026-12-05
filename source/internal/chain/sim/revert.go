package sim

import "encoding/binary"

// RevertReason is the closed cause of a simulated revert (DA-76). A contract's author
// controls revert text, so only this code may leave Go; DecodeRevert is its one source.
type RevertReason string

const (
	RevertInsufficientBalance   RevertReason = "erc20_insufficient_balance"
	RevertInsufficientAllowance RevertReason = "erc20_insufficient_allowance"
	RevertSlippageExceeded      RevertReason = "uniswap_slippage_exceeded"
	RevertExpired               RevertReason = "uniswap_expired"
	RevertArithmeticOverflow    RevertReason = "arithmetic_overflow"
	RevertOther                 RevertReason = "reverted_other"
)

// Valid reports whether r is one of the closed codes.
func (r RevertReason) Valid() bool {
	switch r {
	case RevertInsufficientBalance, RevertInsufficientAllowance, RevertSlippageExceeded, RevertExpired,
		RevertArithmeticOverflow, RevertOther:
		return true
	}
	return false
}

// revertMessages maps the exact Error(string) text of the registry's contracts and standard
// token code to its code. Sources, checked 2026-11-29: OpenZeppelin Contracts ERC20.sol
// v4.4.0 and v4.9.0, Circle FiatTokenV1.sol (USDC), MakerDAO dss dai.sol, Uniswap
// v3-periphery SwapRouter.sol and PeripheryValidation.sol (SwapRouter02 has the same three
// texts), and Uniswap v2-periphery UniswapV2Router02.sol.
var revertMessages = map[string]RevertReason{
	"ERC20: transfer amount exceeds balance":      RevertInsufficientBalance,
	"Dai/insufficient-balance":                    RevertInsufficientBalance,
	"ERC20: insufficient allowance":               RevertInsufficientAllowance,
	"ERC20: transfer amount exceeds allowance":    RevertInsufficientAllowance,
	"Dai/insufficient-allowance":                  RevertInsufficientAllowance,
	"Too little received":                         RevertSlippageExceeded,
	"Too much requested":                          RevertSlippageExceeded,
	"UniswapV2Router: INSUFFICIENT_OUTPUT_AMOUNT": RevertSlippageExceeded,
	"UniswapV2Router: EXCESSIVE_INPUT_AMOUNT":     RevertSlippageExceeded,
	"Transaction too old":                         RevertExpired,
	"UniswapV2Router: EXPIRED":                    RevertExpired,
}

var (
	selectorError = [4]byte{0x08, 0xc3, 0x79, 0xa0} // Error(string)
	selectorPanic = [4]byte{0x4e, 0x48, 0x7b, 0x71} // Panic(uint256)
	// The OpenZeppelin v5 errors ERC20InsufficientBalance(address,uint256,uint256) and
	// ERC20InsufficientAllowance(address,uint256,uint256) (draft-IERC6093.sol v5.0.0).
	selectorERC20InsufficientBalance   = [4]byte{0xe4, 0x50, 0xd3, 0x8c}
	selectorERC20InsufficientAllowance = [4]byte{0xfb, 0x8f, 0x41, 0xb2}
)

// panicArithmetic is the Panic(uint256) code of a checked overflow or underflow (Solidity
// v0.8.28 docs, control-structures.rst).
const panicArithmetic = 0x11

// DecodeRevert reads revert data as Error(string), Panic(uint256) or an OpenZeppelin v5
// insufficient balance or allowance error, each in strict canonical ABI encoding, and returns
// its code. A string counts only when it equals a known message exactly. Anything else,
// including empty, malformed or oversized data, is RevertOther. It returns no part of data.
func DecodeRevert(data []byte) RevertReason {
	if len(data) < 4 || len(data) > maxRevertData {
		return RevertOther
	}
	args := data[4:]
	switch [4]byte(data[:4]) {
	case selectorError:
		if msg, ok := abiString(args); ok {
			if reason, known := revertMessages[msg]; known {
				return reason
			}
		}
	case selectorPanic:
		if len(args) == 32 && wordIs(args, panicArithmetic) {
			return RevertArithmeticOverflow
		}
	case selectorERC20InsufficientBalance:
		if erc20ErrorArgs(args) {
			return RevertInsufficientBalance
		}
	case selectorERC20InsufficientAllowance:
		if erc20ErrorArgs(args) {
			return RevertInsufficientAllowance
		}
	}
	return RevertOther
}

// abiString reads the one string argument of Error(string): the offset 32, the length, then
// the bytes zero-padded to a whole word, with nothing after them.
func abiString(args []byte) (string, bool) {
	if len(args) < 64 || !wordIs(args[:32], 32) || !fitsWord(args[32:64]) {
		return "", false
	}
	size := binary.BigEndian.Uint64(args[56:64])
	if size > uint64(len(args)-64) {
		return "", false
	}
	end := 64 + int(size)
	if len(args) != 64+(int(size)+31)/32*32 || !allZero(args[end:]) {
		return "", false
	}
	return string(args[64:end]), true
}

// erc20ErrorArgs checks the (address, uint256, uint256) arguments of an OpenZeppelin v5
// ERC-20 error: three words, the first a clean address.
func erc20ErrorArgs(args []byte) bool {
	return len(args) == 96 && allZero(args[:12])
}

// wordIs reports whether the 32-byte word w holds v.
func wordIs(w []byte, v uint64) bool {
	return fitsWord(w) && binary.BigEndian.Uint64(w[24:32]) == v
}

// fitsWord reports whether the 32-byte word w holds a value below 2^64.
func fitsWord(w []byte) bool {
	return len(w) == 32 && allZero(w[:24])
}

func allZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}
