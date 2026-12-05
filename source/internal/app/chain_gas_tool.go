package app

import (
	"context"
	"encoding/json"
	"math/big"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/turn"
)

const chainGasTool = "chain_get_gas"

// gasSpec reads the public head of the active network through its RPC: nothing private,
// and only Go-built request values leave.
var gasSpec = turn.Spec{Reads: turn.ReadsNothing, Egress: turn.EgressResolved}

// transferGas is the gas of a plain ETH transfer.
const transferGas = 21000

func (s *toolScope) gasTool() turnTool {
	return turnTool{
		name: chainGasTool, spec: gasSpec, api: s.api,
		description: "Read the current base fee (gwei, tip excluded) of the active network and a plain ETH transfer's fee.",
		schema:      schema(``, ``), execute: s.chainGas,
	}
}

// chainGas reads the latest verified header of the chat's network. Like every chat read it
// waits for the chain gate; GetChainHead does not, so a chip refresh can keep its value.
func (s *toolScope) chainGas(ctx context.Context, _ json.RawMessage) (json.RawMessage, error) {
	rt, err := s.api.openChainAtProfile(ctx, s.rpcProfile.ChainID, &s.rpcProfile)
	if err != nil {
		return nil, err
	}
	defer rt.close()
	rpcCtx, cancel := context.WithTimeout(ctx, rpcRequestTimeout)
	defer cancel()
	head, err := read.ReadHeadWithCaller(rpcCtx, rt.rpc, s.rpcProfile.ChainID)
	if err != nil {
		return nil, mapChainAPIError(err)
	}
	if !head.HasBaseFee {
		return nil, NewError("chain_reader_unavailable", "the block has no base fee")
	}
	baseFee := head.BaseFeeWei.BigInt()
	return json.Marshal(struct {
		Network     string `json:"network"`
		Block       uint64 `json:"block"`
		BlockAge    int64  `json:"block_age_seconds"`
		BaseFeeGwei string `json:"base_fee_gwei"`
		TransferETH string `json:"plain_transfer_fee_eth"`
	}{
		Network:     s.rpcProfile.ChainID.Name(),
		Block:       head.Number,
		BlockAge:    max(s.api.clock().Unix()-int64(head.TimeUnix), 0),
		BaseFeeGwei: formatBase(baseFee, 9),
		TransferETH: formatBase(new(big.Int).Mul(baseFee, big.NewInt(transferGas)), 18),
	})
}
