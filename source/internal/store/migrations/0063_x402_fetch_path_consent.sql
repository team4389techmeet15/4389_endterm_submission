-- Standing x402 fetch approvals now bind to origin + path rather than origin alone.
-- Remove pre-upgrade origin-only fetch rows that can never match a path-scoped
-- destination so Grants does not display dead approvals; users re-approve per path.
DELETE FROM x402_consents
WHERE kind = 'fetch'
  AND destination NOT LIKE 'http://%/%'
  AND destination NOT LIKE 'https://%/%';
