-- Morpho on Ethereum Sepolia (DA-100): one row per reviewed action, settled from its receipt.
CREATE TABLE morpho_actions (
 operation TEXT PRIMARY KEY,
 owner TEXT NOT NULL,
 action TEXT NOT NULL CHECK (action IN ('vault_deposit','vault_withdraw','vault_redeem','supply','withdraw','collateral_supply','collateral_withdraw','borrow','repay',
  'create_market','create_vault','vault_cap','vault_accept_cap','vault_reallocate','vault_fee','vault_rename','liquidate')),
 target_key TEXT NOT NULL,
 target TEXT NOT NULL,
 asset TEXT NOT NULL,
 amount TEXT NOT NULL,
 status TEXT NOT NULL,
 tx_hash TEXT NOT NULL DEFAULT '',
 calldata TEXT NOT NULL,
 batch INTEGER NOT NULL DEFAULT 0,
 error_code TEXT NOT NULL DEFAULT '',
 error_message TEXT NOT NULL DEFAULT '',
 created_ms INTEGER NOT NULL
);
CREATE INDEX morpho_actions_owner_status ON morpho_actions(owner,status);

-- Vaults the signer created through the MetaMorpho V1.1 factory. A row starts pending at
-- the review and becomes confirmed once the creation receipt settles and the factory and
-- the vault's owner() are read back on chain.
CREATE TABLE morpho_vaults (
 address TEXT PRIMARY KEY,
 owner TEXT NOT NULL,
 key TEXT NOT NULL,
 name TEXT NOT NULL,
 symbol TEXT NOT NULL,
 asset TEXT NOT NULL,
 timelock INTEGER NOT NULL,
 operation TEXT NOT NULL,
 status TEXT NOT NULL CHECK (status IN ('pending','confirmed','failed')),
 created_ms INTEGER NOT NULL,
 UNIQUE(owner,key)
);
