# Wordlists

The secret check (D-14 §7.2) matches seed phrases and SLIP-39 shares against these lists. Vendoring them is approved in `D-15`, item 25.

| File | Source | License |
| --- | --- | --- |
| `bip39-english.txt`, `bip39-spanish.txt`, `bip39-french.txt`, `bip39-italian.txt`, `bip39-czech.txt`, `bip39-portuguese.txt` | `bip-0039/` in the bitcoin/bips repository, commit `ada341963ab3916e74c98e6de4ba48babc024a75`, fetched 2026-11-03 | The files carry no license line. The team reports that one of BIP-39's authors confirmed the MIT License in the bips repository (`D-15`, item 25). |
| `slip39.txt` | `shamir_mnemonic/wordlist.txt` in the trezor/python-shamir-mnemonic repository, commit `da7a084b81524bf5049ddf1ce5f396e264bec8a6`, fetched 2026-11-03 | MIT License, Copyright 2019 SatoshiLabs. The full text is in `LICENSE-SLIP39`. |

The lists are used as published. `TestWordlists` checks each file's SHA-256, so a change to any of them fails the tests.
The Chinese, Japanese and Korean BIP-39 lists need matching per character and come later (§7.2).
