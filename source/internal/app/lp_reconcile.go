package app

import (
	"accesslayer/internal/chain/decode"
	"bytes"
	"context"
	"fmt"
	"math/big"
	"strings"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/core"
	"accesslayer/internal/lp"
	"accesslayer/internal/walletbridge"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
)

var lpTransfer = crypto.Keccak256Hash([]byte("Transfer(address,address,uint256)"))

func lpReview(r LPActionRequest, act lp.Action, result []byte, owner core.Address, logs []types.Log) (string, error) {
	var first, second *big.Int
	amounts := func(out []byte, firstWord int) error {
		if len(out) != (firstWord+2)*32 {
			return fmt.Errorf("unexpected liquidity return")
		}
		first = new(big.Int).SetBytes(out[firstWord*32 : (firstWord+1)*32])
		second = new(big.Int).SetBytes(out[(firstWord+1)*32:])
		return nil
	}
	switch r.Action {
	case "mint":
		if err := amounts(result, 2); err != nil {
			return "", err
		}
		id := new(big.Int).SetBytes(result[:32])
		got := lpReceiptID("mint", "", owner, logs)
		if got != id.String() || id.Sign() == 0 {
			return "", fmt.Errorf("no matching position mint")
		}
		if first.Cmp(act.Amount0) > 0 || second.Cmp(act.Amount1) > 0 || first.Cmp(act.Min0) < 0 || second.Cmp(act.Min1) < 0 {
			return "", fmt.Errorf("mint differs from bounds")
		}
		return fmt.Sprintf("Mint a V3 position in the %s%% pool at ticks %d to %d. Estimated deposit %s WETH and %s USDC.", formatBaseString(fmt.Sprint(r.Fee), 4), act.Lower, act.Upper, formatBaseString(second.String(), 18), formatBaseString(first.String(), 6)), nil
	case "increase":
		if err := amounts(result, 1); err != nil {
			return "", err
		}
		if first.Cmp(act.Amount0) > 0 || second.Cmp(act.Amount1) > 0 || first.Cmp(act.Min0) < 0 || second.Cmp(act.Min1) < 0 {
			return "", fmt.Errorf("increase differs from bounds")
		}
		return fmt.Sprintf("Add about %s WETH and %s USDC to V3 position #%s.", formatBaseString(second.String(), 18), formatBaseString(first.String(), 6), r.TokenID), nil
	case "decrease":
		out, err := decode.BytesArray(result)
		if err != nil {
			return "", err
		}
		if len(out) != 2 || amounts(out[0], 0) != nil || first.Cmp(act.Min0) < 0 || second.Cmp(act.Min1) < 0 || amounts(out[1], 0) != nil {
			return "", fmt.Errorf("removal or collection did not meet the reviewed bounds")
		}
		return fmt.Sprintf("Remove %s%% of V3 position #%s and collect about %s WETH and %s USDC, including owed tokens.", r.Percent, r.TokenID, formatBaseString(second.String(), 18), formatBaseString(first.String(), 6)), nil
	case "collect":
		if err := amounts(result, 0); err != nil {
			return "", err
		}
		if first.Sign() == 0 && second.Sign() == 0 {
			return "", NewError("nothing_to_collect", fmt.Sprintf("There are no fees to collect from position #%s.", r.TokenID))
		}
		return fmt.Sprintf("Collect about %s WETH and %s USDC owed to V3 position #%s.", formatBaseString(second.String(), 18), formatBaseString(first.String(), 6), r.TokenID), nil
	case "burn":
		if len(result) != 0 || lpReceiptID("burn", r.TokenID, owner, logs) == "" {
			return "", fmt.Errorf("missing burn event")
		}
		return fmt.Sprintf("Close empty V3 position #%s.", r.TokenID), nil
	}
	return "", fmt.Errorf("unknown V3 liquidity action")
}

func lpReceiptID(kind, id string, owner core.Address, logs []types.Log) string {
	ownerTopic := common.BytesToHash(owner[:])
	for _, l := range logs {
		if l.Removed || l.Address != common.Address(lp.Manager()) || len(l.Topics) == 0 {
			continue
		}
		if kind == "burn" || kind == "mint" {
			if len(l.Topics) != 4 || l.Topics[0] != lpTransfer {
				continue
			}
			got := new(big.Int).SetBytes(l.Topics[3][:]).String()
			if (kind == "mint" && l.Topics[1] == (common.Hash{}) && l.Topics[2] == ownerTopic) ||
				(kind == "burn" && l.Topics[1] == ownerTopic && l.Topics[2] == (common.Hash{}) && id == got) {
				return got
			}
			continue
		}
		sig := map[string]string{"increase": "IncreaseLiquidity(uint256,uint128,uint256,uint256)", "decrease": "DecreaseLiquidity(uint256,uint128,uint256,uint256)", "collect": "Collect(uint256,address,uint256,uint256)"}[kind]
		if len(l.Topics) != 2 || l.Topics[0] != crypto.Keccak256Hash([]byte(sig)) || new(big.Int).SetBytes(l.Topics[1][:]).String() != id {
			continue
		}
		if kind == "collect" && (len(l.Data) != 96 || !bytes.Equal(l.Data[:32], ownerTopic[:])) {
			continue
		}
		return id
	}
	return ""
}

func recordLPWalletResult(ctx context.Context, a *API, result walletbridge.Result) (bool, error) {
	if a.store == nil || (result.Kind != walletbridge.KindSendBatch && result.Kind != walletbridge.KindSignTx) {
		return false, nil
	}
	status, hash := string(result.Status), ""
	if result.Status == walletbridge.StatusOK {
		switch {
		case result.SignTx != nil:
			hash = hexutil.Encode(result.SignTx.TxHash[:])
		case result.SendBatch != nil:
			hash = hexutil.Encode(result.SendBatch.TxHash[:])
		default:
			return false, nil
		}
		status = "submitted"
	}
	return a.store.LPWalletResult(ctx, result.OperationID, status, hash, result.ErrorCode, result.ErrorMessage)
}

func (a *API) reconcileLP(ctx context.Context, owner core.Address) error {
	rows, err := a.store.LPActions(ctx, owner.Checksum(), true)
	if err != nil || len(rows) == 0 {
		return err
	}
	rt, err := a.openChain(ctx, core.Sepolia)
	if err != nil {
		return err
	}
	defer rt.close()
	head, err := rt.reader.RunPass(ctx, func(context.Context, *read.ReadPass) error { return nil })
	if err != nil {
		return err
	}
	for _, row := range rows {
		// read.Mined hashes the transaction and its block header here instead of trusting the RPC.
		m, e := read.Mined(ctx, rt.rpc, common.HexToHash(row.Hash))
		if e != nil || m.Receipt == nil {
			continue
		}
		receipt := m.Receipt
		block := receipt.BlockNumber.Uint64()
		if head.Number < block || head.Number-block < 2 {
			continue
		}
		if row.Kind != "mint" && row.Kind != "increase" {
			if !sentAsReviewed(m.Tx, core.Sepolia, owner, lp.Manager(), row.Calldata) || m.Tx.Value().Sign() != 0 {
				if err := a.store.FinalizeLP(ctx, row, "transaction_mismatch", row.TokenID); err != nil {
					return err
				}
				continue
			}
		}
		status, id := "reverted", row.TokenID
		if receipt.Status == 1 {
			logs := make([]types.Log, 0, len(receipt.Logs))
			for _, log := range receipt.Logs {
				if log != nil {
					logs = append(logs, *log)
				}
			}
			id = lpReceiptID(row.Kind, row.TokenID, owner, logs)
			if row.Kind == "decrease" && lpReceiptID("collect", row.TokenID, owner, logs) == "" {
				id = ""
			}
			status = "transaction_mismatch"
			if id != "" {
				status = "confirmed"
			} else {
				id = row.TokenID
			}
		}
		if err := a.store.FinalizeLP(ctx, row, status, id); err != nil {
			return err
		}
	}
	return nil
}

// sentAsReviewed says tx is the owner's own call of the reviewed calldata to target on
// chainID. The sender comes from the signature under chainID, never from the RPC's from field.
func sentAsReviewed(tx *types.Transaction, chainID core.ChainID, owner, target core.Address, calldata string) bool {
	if tx == nil || tx.To() == nil || !bytes.Equal(tx.To().Bytes(), target[:]) || !strings.EqualFold(hexutil.Encode(tx.Data()), calldata) {
		return false
	}
	sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(int64(chainID))), tx)
	return err == nil && bytes.Equal(sender.Bytes(), owner[:])
}
