-- The bundled simulator is on by default (DA-22, A-10). Settings saved before
-- this change that still have no simulator at all (bundled off and no Anvil
-- URL of the user's own) turn it on; any other saved choice is kept.
UPDATE execution_config
SET anvil_bundled = 1, sim_anvil_url = 'http://127.0.0.1:18545'
WHERE anvil_bundled = 0 AND sim_anvil_url = '';
