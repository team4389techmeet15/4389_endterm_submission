package xchain

import (
	"encoding/binary"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/crypto"
)

// L2Messenger is the L2CrossDomainMessenger predeploy of every OP Stack chain. It relays a
// canonical bridge deposit to the recipient and logs whether the relay succeeded.
var L2Messenger = must("0x4200000000000000000000000000000000000007")

// Topics of the L2CrossDomainMessenger relay events.
var (
	TopicRelayedMessage       = [32]byte(crypto.Keccak256([]byte("RelayedMessage(bytes32)")))
	TopicFailedRelayedMessage = [32]byte(crypto.Keccak256([]byte("FailedRelayedMessage(bytes32)")))
)

var ErrDepositLog = errors.New("bridge: malformed TransactionDeposited log")

// DepositTxHash returns the hash of the L2 deposit transaction that an OptimismPortal
// TransactionDeposited log (version 0) creates: 0x7E followed by the RLP list of the source
// hash, from, to, mint, value, gas, isSystemTx and data. The source hash is user-deposit
// domain 0 over the L1 block hash and the log's index in that block. topics and data are
// the log's own; the from and to of the deposit are topics 1 and 2.
func DepositTxHash(l1BlockHash [32]byte, logIndex uint64, topics [][32]byte, data []byte) ([32]byte, error) {
	if len(topics) != 4 || topics[0] != TopicTransactionDeposited || topics[3] != ([32]byte{}) {
		return [32]byte{}, ErrDepositLog
	}
	// data is the ABI encoding of one bytes value: offset 32, length, then the opaque data.
	if len(data) < 64 || new(big.Int).SetBytes(data[:32]).Cmp(big.NewInt(32)) != 0 {
		return [32]byte{}, ErrDepositLog
	}
	n := new(big.Int).SetBytes(data[32:64])
	if !n.IsUint64() || n.Uint64() > uint64(len(data)-64) || n.Uint64() < 73 {
		return [32]byte{}, ErrDepositLog
	}
	opaque := data[64 : 64+n.Uint64()]
	mint, value := opaque[:32], opaque[32:64]
	gas := binary.BigEndian.Uint64(opaque[64:72])
	creation := opaque[72]
	input := opaque[73:]
	if creation > 1 {
		return [32]byte{}, ErrDepositLog
	}

	var index, domain [32]byte
	binary.BigEndian.PutUint64(index[24:], logIndex)
	source := crypto.Keccak256(domain[:], crypto.Keccak256(l1BlockHash[:], index[:]))

	to := topics[2][12:]
	if creation == 1 {
		to = nil
	}
	list := concat(
		rlpBytes(source),
		rlpBytes(topics[1][12:]),
		rlpBytes(to),
		rlpBytes(trimZeros(mint)),
		rlpBytes(trimZeros(value)),
		rlpBytes(trimZeros(binary.BigEndian.AppendUint64(nil, gas))),
		rlpBytes(nil), // isSystemTx is false for a user deposit
		rlpBytes(input),
	)
	return [32]byte(crypto.Keccak256([]byte{0x7e}, rlpList(list))), nil
}

func rlpBytes(b []byte) []byte {
	if len(b) == 1 && b[0] < 0x80 {
		return []byte{b[0]}
	}
	return append(rlpHeader(0x80, len(b)), b...)
}

func rlpList(payload []byte) []byte { return append(rlpHeader(0xc0, len(payload)), payload...) }

func rlpHeader(base byte, n int) []byte {
	if n < 56 {
		return []byte{base + byte(n)}
	}
	size := trimZeros(binary.BigEndian.AppendUint64(nil, uint64(n)))
	return append([]byte{base + 55 + byte(len(size))}, size...)
}

func trimZeros(b []byte) []byte {
	for len(b) > 0 && b[0] == 0 {
		b = b[1:]
	}
	return b
}

func concat(parts ...[]byte) []byte {
	var out []byte
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// RelayOutcome reads an L2 deposit receipt's logs: "arrived" when the messenger relayed the
// deposit, "relay_failed" when it logged a failed relay, and "" when it logged neither.
func RelayOutcome(logs []Log) string {
	for _, l := range logs {
		if l.Address != L2Messenger || len(l.Topics) == 0 {
			continue
		}
		switch l.Topics[0] {
		case TopicFailedRelayedMessage:
			return "relay_failed"
		case TopicRelayedMessage:
			return "arrived"
		}
	}
	return ""
}
