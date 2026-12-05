-- Each service runs in one mode: included with the app, the user's own, or off.
-- tor_socks_addr and sim_anvil_url keep the address of the user's own service.
-- helios_mode replaces rpc_light_client, and privacy_detector.mode and local_chats replace enabled.
-- Both old columns stay in place and are no longer read.

ALTER TABLE settings
    ADD COLUMN tor_mode TEXT NOT NULL DEFAULT 'off' CHECK (tor_mode IN ('included','own','off'));

UPDATE settings SET tor_mode = 'own' WHERE tor_socks_addr <> '';

INSERT OR IGNORE INTO execution_config (id, sim_anvil_url, allow_rpc_simulation_fallback, rpc_light_client, search_url)
VALUES (1, '', 0, 0, '');

ALTER TABLE execution_config
    ADD COLUMN sim_mode TEXT NOT NULL DEFAULT 'included' CHECK (sim_mode IN ('included','own','off'));

ALTER TABLE execution_config
    ADD COLUMN helios_mode TEXT NOT NULL DEFAULT 'off' CHECK (helios_mode IN ('included','own','off'));

ALTER TABLE execution_config
    ADD COLUMN helios_consensus TEXT NOT NULL DEFAULT '';

-- The state file of the local test network is a constant of the helper host, because the
-- sandboxed app cannot hold a host path. Only the port is stored.
ALTER TABLE execution_config
    ADD COLUMN localnet_port INTEGER NOT NULL DEFAULT 0 CHECK (localnet_port = 0 OR localnet_port BETWEEN 1024 AND 65535);

UPDATE execution_config SET sim_mode = 'own' WHERE sim_anvil_url <> '';

UPDATE execution_config SET helios_mode = 'own' WHERE rpc_light_client = 1;

ALTER TABLE privacy_detector
    ADD COLUMN mode TEXT NOT NULL DEFAULT 'off' CHECK (mode IN ('included','own','off'));

ALTER TABLE privacy_detector
    ADD COLUMN local_chats INTEGER NOT NULL DEFAULT 0 CHECK (local_chats IN (0, 1));

UPDATE privacy_detector SET mode = 'own', local_chats = enabled WHERE secret_ref <> '';

ALTER TABLE model_connections
    ADD COLUMN forwards_remote INTEGER NOT NULL DEFAULT 0 CHECK (forwards_remote IN (0, 1));
