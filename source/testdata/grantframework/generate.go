//go:build ignore

// Replay MetaMask Delegation Framework v1.3.0 broadcast artifacts without a node.
package main

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"log"
	"math/big"
	"os"
	"path/filepath"

	"accesslayer/internal/chain/registry"
	"accesslayer/internal/core"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/state"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/core/vm/runtime"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/holiman/uint256"
)

type broadcast struct {
	Transactions []struct {
		Type        string         `json:"transactionType"`
		Address     common.Address `json:"contractAddress"`
		Transaction struct {
			From  common.Address `json:"from"`
			To    common.Address `json:"to"`
			Input hexutil.Bytes  `json:"input"`
		} `json:"transaction"`
	} `json:"transactions"`
}

func main() {
	if len(os.Args) != 3 {
		log.Fatal("usage: go run ./testdata/grantframework/generate.go <v1.3.0-checkout> <fixture.json.gz>")
	}
	fixture := make(map[core.Address]hexutil.Bytes)
	shared := make(map[core.Address]common.Hash)
	for _, chainID := range append([]core.ChainID{core.Mainnet}, core.AllowedChains()...) {
		codes := replay(os.Args[1], chainID)
		for _, contract := range registry.Framework() {
			code := codes[contract.Address]
			if len(code) == 0 {
				log.Fatalf("missing %s on chain %d", contract.Name, chainID)
			}
			hash := crypto.Keccak256Hash(code)
			if contract.Name == registry.DelegationManager || contract.Name == registry.EIP7702StatelessDeleGator {
				fmt.Printf("%d %s %s\n", chainID, contract.Name, hash.Hex())
			} else if chainID == core.Mainnet {
				shared[contract.Address] = hash
				fmt.Printf("%s %s\n", contract.Name, hash.Hex())
			} else if shared[contract.Address] != hash {
				log.Fatalf("%s runtime differs on chain %d", contract.Name, chainID)
			}
			if chainID == core.Sepolia {
				fixture[contract.Address] = code
			}
		}
	}
	f, err := os.Create(os.Args[2])
	if err != nil {
		log.Fatal(err)
	}
	z := gzip.NewWriter(f)
	if err := json.NewEncoder(z).Encode(fixture); err != nil {
		log.Fatal(err)
	}
	if err := z.Close(); err != nil {
		log.Fatal(err)
	}
	if err := f.Close(); err != nil {
		log.Fatal(err)
	}
}

func replay(source string, chainID core.ChainID) map[core.Address][]byte {
	artifactChain := chainID
	if chainID == core.Anvil {
		artifactChain = core.Sepolia
	}
	config := *params.AllEthashProtocolChanges
	config.ChainID = new(big.Int).SetUint64(uint64(chainID))
	st, err := state.New(types.EmptyRootHash, state.NewDatabaseForTesting())
	if err != nil {
		log.Fatal(err)
	}
	codes := make(map[core.Address][]byte)
	for _, script := range []string{"DeployDelegationFramework", "DeployEIP7702StatelessDeleGator", "DeployCaveatEnforcers"} {
		glob := filepath.Join(source, "broadcast", script+".s.sol", fmt.Sprint(artifactChain), "run-*.json")
		files, err := filepath.Glob(glob)
		if err != nil {
			log.Fatal(err)
		}
		for _, file := range files {
			data, err := os.ReadFile(file)
			if err != nil {
				log.Fatal(err)
			}
			var b broadcast
			if err := json.Unmarshal(data, &b); err != nil {
				log.Fatal(err)
			}
			for _, tx := range b.Transactions {
				addr := core.Address(tx.Address)
				if !registry.IsFrameworkContract(addr) || len(codes[addr]) != 0 {
					continue
				}
				t := tx.Transaction
				if tx.Type != "CREATE2" || core.Address(t.To) != registry.CREATE2Deployer || len(t.Input) <= 32 {
					log.Fatalf("invalid CREATE2 artifact for %s in %s", tx.Address, file)
				}
				cfg := &runtime.Config{ChainConfig: &config, State: st, Origin: t.From, GasPrice: new(big.Int),
					BlockNumber: new(big.Int), Difficulty: new(big.Int), BaseFee: new(big.Int)}
				evm := runtime.NewEnv(cfg)
				code, deployed, _, err := evm.Create2(t.To, t.Input[32:], vm.NewGasBudget(20_000_000, 0),
					new(uint256.Int), new(uint256.Int).SetBytes(t.Input[:32]))
				if err != nil || deployed != tx.Address || len(code) == 0 {
					log.Fatalf("replay %s in %s: deployed %s, error %v", tx.Address, file, deployed, err)
				}
				codes[addr] = code
			}
		}
	}
	return codes
}
