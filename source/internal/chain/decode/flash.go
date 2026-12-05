package decode

import (
	"bytes"
	_ "embed"
	"encoding/hex"
	"fmt"
	"math/big"

	"accesslayer/internal/chain"
	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"golang.org/x/crypto/sha3"
)

var selFlashRun = []byte{0x0b, 0xa9, 0x0a, 0x59}

//go:embed flash_initcode.hex
var flashCreationHex string

type FlashPlan struct {
	Source            uint8
	LoanFee           uint32
	BorrowToken       core.Address
	Amount            *big.Int
	BuyFee, SellFee   uint32
	MinMid, MinProfit *big.Int
	Deadline          uint64
}

// FlashRun decodes run(Plan) of the FlashArb receiver with a borrow token of usdc or weth.
func FlashRun(data []byte, usdc, weth core.Address) (FlashPlan, error) {
	p, err := flashTerms(data)
	if err != nil {
		return FlashPlan{}, err
	}
	if p.BorrowToken != usdc && p.BorrowToken != weth {
		return FlashPlan{}, fmt.Errorf("%w: flash token", ErrMalformed)
	}
	return p, nil
}

// flashTerms decodes run(Plan) with any non-zero borrow token; CheckTargets checks it.
func flashTerms(data []byte) (FlashPlan, error) {
	bad := func(s string) (FlashPlan, error) { return FlashPlan{}, fmt.Errorf("%w: flash %s", ErrMalformed, s) }
	if len(data) != 4+9*wordSize || !bytes.Equal(data[:4], selFlashRun) {
		return bad("call")
	}
	w := func(i int) []byte { return data[4+i*wordSize : 4+(i+1)*wordSize] }
	u64 := func(i int) (uint64, bool) {
		if !zeroBytes(w(i)[:24]) {
			return 0, false
		}
		return new(big.Int).SetBytes(w(i)).Uint64(), true
	}
	source, ok := u64(0)
	if !ok || source != 1 { // only a Uniswap V3 pool lends; the receiver's Balancer path is never signed
		return bad("source")
	}
	loan, ok := u64(1)
	if !ok || loan > 10000 {
		return bad("loan fee")
	}
	token, ok := addr(w(2))
	if !ok {
		return bad("token")
	}
	buy, ok := u64(4)
	if !ok {
		return bad("buy fee")
	}
	sell, ok := u64(5)
	if !ok {
		return bad("sell fee")
	}
	validFee := func(f uint64) bool { return f == 100 || f == 500 || f == 3000 || f == 10000 }
	if !validFee(buy) || !validFee(sell) || buy == sell || source == 0 && loan != 0 || source == 1 && (!validFee(loan) || loan == buy || loan == sell) {
		return bad("venues")
	}
	amount, mid, profit := new(big.Int).SetBytes(w(3)), new(big.Int).SetBytes(w(6)), new(big.Int).SetBytes(w(7))
	deadline, ok := u64(8)
	if !ok || amount.Sign() <= 0 || mid.Sign() <= 0 || profit.Sign() <= 0 || deadline == 0 {
		return bad("terms")
	}
	return FlashPlan{uint8(source), uint32(loan), token, amount, uint32(buy), uint32(sell), mid, profit, deadline}, nil
}

func zeroBytes(b []byte) bool {
	for _, v := range b {
		if v != 0 {
			return false
		}
	}
	return true
}

func FlashCreationCode() []byte {
	s := bytes.TrimSpace([]byte(flashCreationHex))
	s = bytes.TrimPrefix(s, []byte("0x"))
	b, err := hex.DecodeString(string(s))
	if err != nil {
		panic("decode: invalid flash artifact")
	}
	return b
}

// FlashReceiver is the CREATE2 address of owner's receiver from deployer, with
// salt = bytes32(owner) and the owner as the constructor argument.
func FlashReceiver(deployer, owner core.Address) core.Address {
	init := append(FlashCreationCode(), addressWordDecode(owner)...)
	salt := addressWordDecode(owner)
	initHash := keccakDecode(init)
	pre := append([]byte{0xff}, deployer[:]...)
	pre = append(pre, salt...)
	pre = append(pre, initHash[:]...)
	h := keccakDecode(pre)
	var out core.Address
	copy(out[:], h[12:])
	return out
}

func FlashDeploy(data []byte, owner core.Address) error {
	creation := FlashCreationCode()
	wantLen := 32 + len(creation) + 32
	if len(data) != wantLen || !bytes.Equal(data[:32], addressWordDecode(owner)) || !bytes.Equal(data[32:32+len(creation)], creation) || !bytes.Equal(data[32+len(creation):], addressWordDecode(owner)) {
		return fmt.Errorf("%w: flash deployment", ErrMalformed)
	}
	return nil
}

func addressWordDecode(a core.Address) []byte { w := make([]byte, 32); copy(w[12:], a[:]); return w }
func keccakDecode(b []byte) [32]byte {
	h := sha3.NewLegacyKeccak256()
	_, _ = h.Write(b)
	var out [32]byte
	h.Sum(out[:0])
	return out
}

func mustDecodeAddress(s string) core.Address {
	a, err := core.ParseAddress(s)
	if err != nil {
		panic(err)
	}
	return a
}

// decodeFlashDeploy decodes the call to the CREATE2 deployer that deploys a receiver: the
// salt word, the pinned creation code and the constructor argument, with no selector. The
// salt and the argument are the same owner, who is the receiver's only beneficiary.
func decodeFlashDeploy(p chain.Payload, _ Targets) (DefiCall, error) {
	creation := FlashCreationCode()
	if !p.Value.IsZero() || len(p.Data) != 2*wordSize+len(creation) {
		return DefiCall{}, malformed("flash deployment length or value")
	}
	owner, err := addressWord(p.Data[:wordSize])
	if err != nil || owner.IsZero() || !bytes.Equal(p.Data[wordSize:wordSize+len(creation)], creation) || !bytes.Equal(p.Data[wordSize+len(creation):], p.Data[:wordSize]) {
		return DefiCall{}, malformed("flash deployment")
	}
	return DefiCall{Kind: KindFlashDeploy, Target: p.To, Recipient: owner}, nil
}

// isFlashReceiver reports whether p goes to the sender's own receiver: the CREATE2 address
// that the pinned deployer gives for the sender.
func isFlashReceiver(p chain.Payload, t Targets) bool {
	deployer, ok := t.Pinned(registry.RoleFlashDeployer)
	return ok && !p.From.IsZero() && p.To == FlashReceiver(deployer, p.From)
}

// decodeFlashRun decodes run(Plan) sent to the sender's own receiver. The receiver pays
// its profit only to its owner, the sender, so Recipient is the sender.
func decodeFlashRun(p chain.Payload) (DefiCall, error) {
	if !p.Value.IsZero() {
		return DefiCall{}, malformed("flash_arbitrage must not carry value")
	}
	plan, err := flashTerms(p.Data)
	if err != nil {
		return DefiCall{}, err
	}
	units := func(n *big.Int) core.Units { u, _ := core.UnitsFromBigInt(n); return u }
	return DefiCall{
		Kind: KindFlashArbitrage, Target: p.To, Recipient: p.From, Token: plan.BorrowToken, Amount: units(plan.Amount), Deadline: plan.Deadline,
		Flash: FlashCall{Source: plan.Source, LoanFee: plan.LoanFee, BuyFee: plan.BuyFee, SellFee: plan.SellFee, MinMid: units(plan.MinMid), MinProfit: units(plan.MinProfit)},
	}, nil
}
