package app

import (
	_ "embed"
	"encoding/json"
	"strconv"
	"strings"

	"accesslayer/internal/watch"
)

// Known-good baselines of every pinned contract the watcher follows (DA-99), recorded on
// chain at one block per chain by TestRecordWatchPinnedBaselines. A fresh install compares
// its first read with these instead of trusting the chain as it finds it, so a contract
// that changed before the user ever ran the app still raises an alert.
//
//go:embed watch_pinned_baselines.json
var watchPinnedJSON []byte

type watchPinnedFile struct {
	RecordedOn string                                  `json:"recordedOn"`
	Blocks     map[string]uint64                       `json:"blocks"`
	Baselines  map[string]map[string]watchPinnedRecord `json:"baselines"`
}

type watchPinnedRecord struct {
	Name     string `json:"name"`
	CodeHash string `json:"codeHash"`
	Impl     string `json:"impl,omitempty"`
	Admin    string `json:"admin,omitempty"`
	Beacon   string `json:"beacon,omitempty"`
}

var watchPinned = func() watchPinnedFile {
	var f watchPinnedFile
	if err := json.Unmarshal(watchPinnedJSON, &f); err != nil {
		panic("watch_pinned_baselines.json: " + err.Error())
	}
	return f
}()

// watchPinnedLookup is the baseline lookup the integrity rule uses; tests on a fake chain
// replace it, because the fake chain's code is not the real contracts'.
var watchPinnedLookup = pinnedBaseline

// pinnedBaseline returns the shipped baseline of addr on chain, if any.
func pinnedBaseline(chain uint64, addrLowerHex string) (watch.Baseline, bool) {
	rec, ok := watchPinned.Baselines[strconv.FormatUint(chain, 10)][strings.ToLower(addrLowerHex)]
	if !ok {
		return watch.Baseline{}, false
	}
	return watch.Baseline{CodeHash: rec.CodeHash, Impl: rec.Impl, Admin: rec.Admin, Beacon: rec.Beacon, Block: watchPinned.Blocks[strconv.FormatUint(chain, 10)]}, true
}
