package app

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"accesslayer/internal/chain/read"
	"accesslayer/internal/chain/rpc"
)

// Constants for the Helios checkpoint check on Sepolia (design section 6.3).
const (
	// sepoliaBeaconGenesisTime is the genesis time of the Sepolia beacon chain:
	// "Genesis Time: 1655733600 (Jun-20-2022 02:00:00 PM +UTC)" in the Bepolia
	// section of https://github.com/eth-clients/sepolia, which equals
	// MIN_GENESIS_TIME 1655647200 plus GENESIS_DELAY 86400 in
	// https://github.com/eth-clients/sepolia/blob/main/metadata/config.yaml.
	// Checked 2026-11-27.
	sepoliaBeaconGenesisTime uint64 = 1655733600
	// sepoliaSecondsPerSlot is SECONDS_PER_SLOT in the same config.yaml.
	sepoliaSecondsPerSlot uint64 = 12
	// beaconRootsAddress is BEACON_ROOTS_ADDRESS
	// 0x000F3df6D732807Ef1319fB7B8bB8522d0Beac02 from
	// https://eips.ethereum.org/EIPS/eip-4788, checked 2026-11-27.
	beaconRootsAddress = "0x000f3df6d732807ef1319fb7b8bb8522d0beac02"
	// checkpointSearchSlots is how many slots after the checkpoint the check
	// tries before it gives up.
	checkpointSearchSlots = 32
	// rpcRevertCode is the JSON-RPC error code of a reverted eth_call.
	// go-ethereum answers a revert with code 3 even when the revert data is
	// empty (internal/ethapi/api.go Call and errors.go revertError, master,
	// checked 2026-11-27).
	rpcRevertCode = 3
)

var (
	// ErrCheckpointMismatch means the active network's parentBeaconBlockRoot
	// disagrees with the consensus server's finalized root.
	ErrCheckpointMismatch = errors.New("helios checkpoint: the network and the consensus server disagree")
	// ErrCheckpointUnverified means the active network could not confirm the checkpoint.
	ErrCheckpointUnverified = errors.New("helios checkpoint: the network could not confirm the checkpoint")

	errFinalizedHeader = errors.New("helios checkpoint: malformed finalized header")
)

// parseFinalizedHeader reads data.root and data.header.message.slot from a
// beacon API /eth/v1/beacon/headers/finalized response.
func parseFinalizedHeader(body []byte) (root [32]byte, slot uint64, err error) {
	var resp struct {
		Data *struct {
			Root   *string `json:"root"`
			Header *struct {
				Message *struct {
					Slot *string `json:"slot"`
				} `json:"message"`
			} `json:"header"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &resp); err != nil {
		return root, 0, errFinalizedHeader
	}
	d := resp.Data
	if d == nil || d.Root == nil || d.Header == nil || d.Header.Message == nil || d.Header.Message.Slot == nil {
		return root, 0, errFinalizedHeader
	}
	root, ok := parseRoot32(*d.Root)
	if !ok || root == [32]byte{} {
		return [32]byte{}, 0, errFinalizedHeader
	}
	s := *d.Header.Message.Slot
	if s == "" || s[0] < '0' || s[0] > '9' {
		return [32]byte{}, 0, errFinalizedHeader
	}
	slot, err = strconv.ParseUint(s, 10, 64)
	if err != nil {
		return [32]byte{}, 0, errFinalizedHeader
	}
	return root, slot, nil
}

func parseRoot32(s string) ([32]byte, bool) {
	var root [32]byte
	h, ok := strings.CutPrefix(s, "0x")
	if !ok || len(h) != 64 {
		return root, false
	}
	if _, err := hex.Decode(root[:], []byte(h)); err != nil {
		return root, false
	}
	return root, true
}

// verifyCheckpoint checks root, the finalized beacon block root at slot from
// the consensus server, against the active network read through caller, which
// must be the profile RPC and not Helios.
//
// EIP-4788 stores each execution block's parentBeaconBlockRoot under the
// block's timestamp, and its contract reverts for a timestamp with no block.
// The block at slot n has timestamp genesis + n*12 (process_execution_payload
// asserts payload.timestamp == compute_time_at_slot(genesis_time, slot) in
// consensus-specs specs/bellatrix/beacon-chain.md, checked 2026-11-27).
// The first block after slot therefore has root as its parent. For k from 1
// to 32 the check reads the root stored for slot+k: a revert means that slot
// has no block, so it tries the next one; the first stored root decides.
// Any read failure other than a revert stops the check. An answer that is not
// a 32-byte root is unverified, not a mismatch, because a provider can answer
// an empty slot with "0x" instead of a revert.
func verifyCheckpoint(ctx context.Context, caller read.Caller, root [32]byte, slot uint64) error {
	if slot > (math.MaxUint64-sepoliaBeaconGenesisTime)/sepoliaSecondsPerSlot-checkpointSearchSlots {
		return fmt.Errorf("%w: slot %d is out of range", ErrCheckpointUnverified, slot)
	}
	for k := uint64(1); k <= checkpointSearchSlots; k++ {
		var ts [32]byte
		binary.BigEndian.PutUint64(ts[24:], sepoliaBeaconGenesisTime+(slot+k)*sepoliaSecondsPerSlot)
		raw, err := caller.Call(ctx, "eth_call", map[string]string{
			"to":   beaconRootsAddress,
			"data": "0x" + hex.EncodeToString(ts[:]),
		}, "latest")
		if err != nil {
			var rem *rpc.RemoteError
			if errors.As(err, &rem) && rem.Code == rpcRevertCode {
				continue
			}
			return fmt.Errorf("%w: %w", ErrCheckpointUnverified, err)
		}
		var result string
		got, ok := [32]byte{}, json.Unmarshal(raw, &result) == nil
		if ok {
			got, ok = parseRoot32(result)
		}
		switch {
		case !ok:
			return fmt.Errorf("%w: the answer for slot %d is not a 32-byte root", ErrCheckpointUnverified, slot+k)
		case got != root:
			return ErrCheckpointMismatch
		}
		return nil
	}
	return fmt.Errorf("%w: no block in the %d slots after the checkpoint", ErrCheckpointUnverified, checkpointSearchSlots)
}
