package lending

import (
	"accesslayer/internal/core"
	"bytes"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"slices"
)

// A successful receipt must contain the market event for the reviewed action.
func MatchesEvent(logs []*types.Log, m Market, owner core.Address, action string, amount core.Units) bool {
	addressWord := func(a core.Address) common.Hash { return common.BytesToHash(a[:]) }
	pool, asset := addressWord(m.Pool), addressWord(m.Underlying)
	user := addressWord(owner)
	value := common.BigToHash(amount.BigInt())
	emitter := m.Pool
	var topics []common.Hash
	var data []byte
	switch action {
	case "approve":
		emitter = m.Underlying
		topics = []common.Hash{crypto.Keccak256Hash([]byte("Approval(address,address,uint256)")), user, pool}
		data = value.Bytes()
	case "supply":
		topics = []common.Hash{crypto.Keccak256Hash([]byte("Supply(address,address,address,uint256,uint16)")), asset, user, {}}
		data = append(user.Bytes(), value.Bytes()...)
	case "withdraw":
		topics = []common.Hash{crypto.Keccak256Hash([]byte("Withdraw(address,address,address,uint256)")), asset, user, user}
		data = value.Bytes()
	default:
		return false
	}
	for _, log := range logs {
		if log != nil && !log.Removed && bytes.Equal(log.Address.Bytes(), emitter[:]) && slices.Equal(log.Topics, topics) && bytes.Equal(log.Data, data) {
			return true
		}
	}
	return false
}
