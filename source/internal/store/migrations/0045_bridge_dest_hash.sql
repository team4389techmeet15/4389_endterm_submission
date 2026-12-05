-- The hash of the L2 deposit transaction of a canonical bridge deposit to Base or OP Sepolia,
-- derived from the L1 receipt's TransactionDeposited log, so arrival is read from that
-- transaction's receipt and not guessed from the destination balance.
ALTER TABLE bridge_transfers ADD COLUMN dest_tx_hash TEXT NOT NULL DEFAULT '';
