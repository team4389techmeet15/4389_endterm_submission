# Delegation Framework test fixture

`runtime-sepolia.json.gz` contains runtime code from MetaMask Delegation Framework v1.3.0 for the 13 contracts in `registry.Framework()`, including the `RedeemerEnforcer` that x402 payments use.
The Anvil x402 test loads this bytecode locally.
It uses a synthetic token and generated test accounts.

`generate.go` replays the published CREATE2 transactions and checks the derived contract addresses.
It prints the code hashes used by `internal/chain/registry/framework_runtime.go`.
With a local checkout of Delegation Framework v1.3.0, run this command from the Verity repository root.

```sh
go run ./testdata/grantframework/generate.go /path/to/delegation-framework ./testdata/grantframework/runtime-sepolia.json.gz
```

The [Delegation Framework v1.3.0 source and build instructions](https://github.com/MetaMask/delegation-framework/tree/v1.3.0) cover this fixture.
The [deployment artifacts](https://github.com/MetaMask/delegation-framework/tree/v1.3.0/broadcast) supply the transaction inputs.
The [MIT](LICENSE-MIT.md) and [Apache-2.0](LICENSE-APACHE2.md) files contain the upstream license terms.

The tagged repository pins these dependencies in its submodule references.

| Source | License |
| --- | --- |
| [OpenZeppelin Contracts](https://github.com/OpenZeppelin/openzeppelin-contracts/tree/105fa4e1b0832a6a40cb7ba6e545bb844f02a711) | [MIT](LICENSE-OpenZeppelin.txt) |
| [ERC-7579 implementation](https://github.com/erc7579/erc7579-implementation/tree/16138d1afd4e9711f6c1425133538837bd7787b5) | [MIT](LICENSE-ERC7579.txt) |
| [Account Abstraction interfaces](https://github.com/eth-infinitism/account-abstraction/tree/7af70c8993a6f42973f520ae0752386a5032abe7/contracts/interfaces) | [GPL-3.0](LICENSE-Account-Abstraction.txt) |
