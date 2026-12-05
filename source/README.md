# Verity Source Code (Team 4389)

This directory contains the complete source code for Verity, a local, non-custodial Ethereum wallet access layer for macOS (`arm64`), iOS (`mobile/`), and a draft Linux build, together with the static distribution landing page (`verity-landing/`).

- Setup, build, and resource usage: [../docs/README.md](../docs/README.md)
- Component inventory, trust boundaries, and signing authority: [../docs/components.md](../docs/components.md)
- Failure analysis, controlled comparisons, and known limits: [../docs/failure_analysis.md](../docs/failure_analysis.md)
- Runnable test and evaluation suite: [../tests/README.md](../tests/README.md)
- Reused components and paid-service disclosures: [DISCLOSURES.md](DISCLOSURES.md)

| Area | Scope | Details |
| --- | --- | --- |
| Networks & assets | Testnets only | Sepolia (`11155111`: `ETH`, `USDC`, `WETH`, `LINK`) and local Anvil (`31337`: `ETH` and mainnet-copy tokens `WETH`, `USDC`, `DAI`, `USDT`, `WBTC`, `stETH`, `wstETH`, `rETH`). Ethereum mainnet (`1`) is hard-refused in code. |

Note: GMX V2 is called through its deployed contract ABI for Arbitrum Sepolia; no GMX source code is copied into this repository (GMX synthetics is licensed under BUSL-1.1).
