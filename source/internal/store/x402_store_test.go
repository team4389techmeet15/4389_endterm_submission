package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"accesslayer/internal/core"
)

func TestX402PaymentsRecordSettleAndSum(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	addr := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	p := X402Payment{ID: "x1", Kind: X402KindFetch, ResourceOrigin: "api.example.com", ChainID: 11155111, Asset: addr, AssetSymbol: "USDC",
		Amount: "250000", PayTo: addr, Facilitator: addr, GrantID: "g1", Delegator: addr, Session: addr,
		RedelegationHash: "0x" + strings.Repeat("ab", 32), Expiry: 100, Status: X402Signed, CreatedAtMs: 1000, UpdatedAtMs: 1000}
	q := p
	q.ID, q.Amount, q.CreatedAtMs = "x2", "100", 2000
	old := p
	old.ID, old.CreatedAtMs = "x0", 10
	consent := X402Consent{ID: "rule", X402ConsentScope: X402ConsentScope{
		Kind: X402KindFetch, Destination: p.ResourceOrigin, ChainID: core.Sepolia,
		Asset: addr, PayTo: addr, Facilitator: addr, GrantID: p.GrantID, Owner: addr,
	}}
	if err := s.AddX402Payment(ctx, p, &consent); err != nil {
		t.Fatal(err)
	}
	for _, x := range []X402Payment{q, old} {
		if err := s.AddX402Payment(ctx, x, nil); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.RecordX402MerchantResponse(ctx, "x2", "failed", "", "insufficient_funds", 3000); err != nil {
		t.Fatal(err)
	}
	sum, err := s.X402Reserved(ctx, p.GrantID, 7, 99)
	if err != nil || sum.String() != "500100" {
		t.Fatalf("reserved before expiry = %v, %v", sum, err)
	}
	sum, err = s.X402Reserved(ctx, p.GrantID, 7, 100)
	if err != nil || sum.Sign() != 0 {
		t.Fatalf("reserved at expiry = %v, %v", sum, err)
	}
	sum, err = s.X402AuthorizedSince(ctx, core.Sepolia, addr, addr, 500)
	if err != nil || sum.String() != "250100" {
		t.Fatalf("rolling authorizations = %v, %v", sum, err)
	}
	if approved, err := s.X402HasConsent(ctx, consent.X402ConsentScope); err != nil || !approved {
		t.Fatalf("consent = %v, %v", approved, err)
	}
	if err := s.RemoveX402Consent(ctx, core.Sepolia, addr, consent.ID); err != nil {
		t.Fatal(err)
	}
	if approved, err := s.X402HasConsent(ctx, consent.X402ConsentScope); err != nil || approved {
		t.Fatalf("removed consent = %v, %v", approved, err)
	}
	list, err := s.ListX402Payments(ctx, 10)
	if err != nil || len(list) != 3 || list[0].ID != "x2" || list[0].ErrorReason != "insufficient_funds" {
		t.Fatalf("list = %+v, %v", list, err)
	}
	bad := p
	bad.ID, bad.Amount = "x9", "1.5"
	if err := s.AddX402Payment(ctx, bad, nil); err == nil {
		t.Fatal("decimal amount accepted")
	}
}

// TestMigration0058 proves the rebuild keeps every x402 payment and standing approval
// column and lets facilitator hold a comma-separated list of 1 to 8 addresses.
func TestMigration0058(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	rawDB, apply := rawMigratedDB(t, dataDir)
	for _, m := range schemaMigrations[:57] {
		apply(shippedFile(t, m), m.version)
	}
	a := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	h := "0x" + strings.Repeat("ab", 32)
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO x402_payments VALUES ('x1', 'model', 'http://127.0.0.1:4020/v1/chat/completions', 11155111, ?, 'USDC', '10000', ?, ?, 'g1',
			?, ?, ?, 99, 1, 'signed', ?, 'reason', 5, 6, 7, 8, 'reported', 9, 10, 1);
		INSERT INTO x402_consents VALUES ('c1', 'model', 'http://127.0.0.1:4020/v1/chat/completions', 11155111, ?, ?, ?, 'g1', ?);`,
		a, a, a, a, a, h, h, a, a, a, a); err != nil {
		t.Fatalf("seed v57 db: %v", err)
	}
	closeRawDB(t, rawDB, dataDir)

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open v57 db: %v", err)
	}
	defer s.Close()
	rows, err := s.ListX402Payments(ctx, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("payments after the rebuild = %+v, %v", rows, err)
	}
	r := rows[0]
	if r.Facilitator != a || r.SettlementTx != h || r.ErrorReason != "reason" || r.CreatedAtMs != 5 || r.UpdatedAtMs != 6 ||
		r.AuthorizedBlock != 7 || r.SettlementBlock != 8 || r.MerchantStatus != "reported" || r.ScanFromBlock != 10 || !r.ScanComplete ||
		r.Expiry != 99 || !r.Confirmed || r.Status != X402Signed {
		t.Fatalf("payment after the rebuild = %+v", r)
	}
	consents, err := s.ListX402Consents(ctx, core.Sepolia, a)
	if err != nil || len(consents) != 1 || consents[0].Facilitator != a || consents[0].GrantID != "g1" {
		t.Fatalf("consents after the rebuild = %+v, %v", consents, err)
	}
	b := "0xfB6916095ca1df60bB79Ce92cE3Ea74c37c5d359"
	ok := X402Payment{ID: "x2", Kind: X402KindModel, ResourceOrigin: "o", ChainID: 11155111, Asset: a, AssetSymbol: "USDC",
		Amount: "1", PayTo: a, Facilitator: a + "," + b, GrantID: "g1", Delegator: a, Session: a,
		RedelegationHash: h, Expiry: 100, Status: X402Signed, CreatedAtMs: 1, UpdatedAtMs: 1}
	if err := s.AddX402Payment(ctx, ok, nil); err != nil {
		t.Fatalf("two facilitators refused: %v", err)
	}
	for _, bad := range []string{a + ",", a + ";" + b, strings.TrimSuffix(strings.Repeat(a+",", 9), ",")} {
		p := ok
		p.ID, p.Facilitator = "x3", bad
		if err := s.AddX402Payment(ctx, p, nil); err == nil {
			t.Fatalf("facilitator %q accepted", bad)
		}
	}
}

// TestMigration0059 proves the rebuild of the session key, nonce and grant request tables
// keeps their rows and the rows of the tables that reference them, keeps every foreign key
// satisfied, and lets the three tables take the L2 test networks but not Mainnet.
func TestMigration0059(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	rawDB, apply := rawMigratedDB(t, dataDir)
	for _, m := range schemaMigrations[:58] {
		apply(shippedFile(t, m), m.version)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO session_delegates VALUES (11155111, zeroblob(20), x'0303030303030303030303030303030303030303', '0123456789abcdef0123456789abcdef');
		INSERT INTO grant_nonces SELECT chain_id, signer, zeroblob(8) FROM session_delegates;
		INSERT INTO grant_pending_transactions (chain_id, signer, nonce, tx_hash, signed_transaction)
			SELECT chain_id, signer, zeroblob(8), randomblob(32), x'00' FROM grant_nonces;
		INSERT INTO grants SELECT 'g1', chain_id, owner, signer, randomblob(32), randomblob(32), x'00' FROM session_delegates;
		INSERT INTO grant_requests VALUES ('op1', 11155111, zeroblob(20), 'p', 1, 2, x'00', NULL, 'verified');`); err != nil {
		t.Fatalf("seed v58 db: %v", err)
	}
	closeRawDB(t, rawDB, dataDir)

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open v58 db: %v", err)
	}
	defer s.Close()
	for _, table := range []string{"session_delegates", "grant_nonces", "grant_pending_transactions", "grants", "grant_requests"} {
		var n int
		if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s after the rebuild = %d rows, %v", table, n, err)
		}
	}
	rows, err := s.db.QueryContext(ctx, `PRAGMA foreign_key_check`)
	if err != nil {
		t.Fatal(err)
	}
	if rows.Next() {
		t.Fatal("a foreign key is broken after the rebuild")
	}
	rows.Close()
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO session_delegates VALUES (84532, x'0101010101010101010101010101010101010101', x'0202020202020202020202020202020202020202', 'fedcba9876543210fedcba9876543210');
		INSERT INTO grant_nonces VALUES (421614, x'0202020202020202020202020202020202020202', zeroblob(8));
		INSERT INTO grant_requests VALUES ('op2', 11155420, zeroblob(20), 'p', 1, 2, x'00', NULL, 'waiting');`); err != nil {
		t.Fatalf("L2 rows refused: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO grant_requests VALUES ('op3', 1, zeroblob(20), 'p', 1, 2, x'00', NULL, 'waiting')`); err == nil {
		t.Fatal("grant_requests accepted Mainnet")
	}
}

// TestMigration0063 proves legacy origin-only x402 fetch consents are removed on upgrade
// while path-scoped fetch consents and search/model consents survive untouched.
func TestMigration0063(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	rawDB, apply := rawMigratedDB(t, dataDir)
	for _, m := range schemaMigrations[:62] {
		apply(shippedFile(t, m), m.version)
	}
	a := "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed"
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO x402_consents VALUES
			('legacy-https', 'fetch',  'https://api.example.com',           11155111, ?, ?, ?, 'g1', ?),
			('legacy-http',  'fetch',  'http://127.0.0.1:4020',             11155111, ?, ?, ?, 'g1', ?),
			('path-fetch',   'fetch',  'https://api.example.com/v1/data',   11155111, ?, ?, ?, 'g1', ?),
			('root-fetch',   'fetch',  'https://api.example.com/',          11155111, ?, ?, ?, 'g1', ?),
			('model-origin', 'model',  'https://openrouter.ai',             11155111, ?, ?, ?, 'g1', ?),
			('search-origin','search', 'https://search.example.com',        11155111, ?, ?, ?, 'g1', ?);`,
		a, a, a, a,
		a, a, a, a,
		a, a, a, a,
		a, a, a, a,
		a, a, a, a,
		a, a, a, a); err != nil {
		t.Fatalf("seed v62 db: %v", err)
	}
	closeRawDB(t, rawDB, dataDir)

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open v62 db: %v", err)
	}
	defer s.Close()
	got, err := s.ListX402Consents(ctx, core.Sepolia, a)
	if err != nil {
		t.Fatalf("ListX402Consents: %v", err)
	}
	kept := map[string]bool{}
	for _, c := range got {
		kept[c.ID] = true
	}
	for _, dropped := range []string{"legacy-https", "legacy-http"} {
		if kept[dropped] {
			t.Errorf("legacy origin-only fetch consent %q survived migration 0063", dropped)
		}
	}
	for _, want := range []string{"path-fetch", "root-fetch", "model-origin", "search-origin"} {
		if !kept[want] {
			t.Errorf("valid consent %q was unexpectedly removed by migration 0063", want)
		}
	}
}
