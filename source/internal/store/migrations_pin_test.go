package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

// shippedMigrations pins every migration a build has applied to a user's database. A
// database never runs an applied migration again, so a change to one of these files does
// not reach existing users: add a new migration instead and pin it here.
var shippedMigrations = map[string]string{
	"0001_init.sql":                    "c5934e1373a65ab436532b7157a840ea7c67d5a42aa56d68208c3f94357d5e3c",
	"0002_layer1_egress_tor.sql":       "67271e1c4d0d29b47f382cb9a4224537d7d3ee4994dd5e59d429036a6f356bf3",
	"0003_layer2_privacy_vault.sql":    "e1b8458f041319c65accda4a76647a25eb1ab89a49f73bd5dafc15ea2be0eb5a",
	"0004_turns.sql":                   "e80fedf6937e0ec259b8d43bb70d9f2032a46a0902da3fa130b01dd49f5a471f",
	"0005_intent_requests.sql":         "abe4fff390c301ea5fe4d08fd16cbe7230e0f2f19d18b28f5e46084e89926bbe",
	"0006_execution.sql":               "30e22247cd5f7bbb9bd48b5ea4424b1fc8d8e6528662152dc5f7252edb5b8668",
	"0007_aliases_contacts.sql":        "0308f095cdc3259fd47c8c472402451d44d73d5c9bf3c539c665828eb9484e29",
	"0008_contact_source.sql":          "40d817178a69f0f77436b27807b656b30a66b073a55454a5d7cfa02e8d7543b0",
	"0009_label_alias_kinds.sql":       "6e92d098c40418b7e69455cf4d7ff81ba6139d27bca7e6a3e78b14d702e12abe",
	"0010_configuration.sql":           "931d1f24d6bb62ee6493d77b100e4dec3040f6a8b76b0c4493da90bb838b4f7f",
	"0011_disclosure.sql":              "7f904d7429514e9fc421c047bb496b65229552a807b59585cea57c6c0bea56ca",
	"0012_privacy_display.sql":         "20976496ccdaec04055e5a6ffe243cb340bcae9b64d90086f5a8022d3b252162",
	"0013_chain.sql":                   "62f05c0147f76c3fa5715f585bcfd2e48dda8426ab7847ec2ecb54185fe256b8",
	"0014_x402_payments.sql":           "de42929b76e8ad187e9bf71eb054abe8f2f899f03e1dc814736de35c13eadcaa",
	"0015_railgun.sql":                 "4ed8412c7cd57c995f72bf8b2dd4b9054d78013e7957ddad882f45f0e8cd6c5b",
	"0016_railgun_engine.sql":          "4afccd1ab972d430bb3a7aed7194fb00e2212d7552ba511c2681a9e92c97b8c5",
	"0017_railgun_enabled.sql":         "f1c47c20a60da7924e13a8fafc6522c772891d781d2f2bd406d9d846cec0e41d",
	"0018_ens_lookups.sql":             "1b30d06b9c2efda8d35eab149889496a480f4f4af1c0c82dd5fb1016abeb8008",
	"0019_global_vault.sql":            "a4bf4ee49243c4893af59258397e396d6b3cb10201412c146ede597e3a8fd51a",
	"0020_turn_step_calls.sql":         "7c82da3a2b067088ff1eafa3d4132e66ac7c020c72f2c62032fb486e0fd7eadc",
	"0021_model_json_fallback.sql":     "561fa492e6ffc132cd314b7401ad4851b11cee37320cf03eda418860ce382ddc",
	"0022_turn_environment.sql":        "cc266e512270a23ed8c48ac7526ed4958af455aefe5c54af9b37872ef450f019",
	"0023_probe_budget.sql":            "b927ff76eeb44c8f591292168f8ee91fc15aab56a94f250289aabe898e1883b3",
	"0024_drafts.sql":                  "f895c6156d397f3ab25b8518085158a0496c91e63305988139cb5236222d215f",
	"0025_explain_only.sql":            "5db4bb99f9de06e8a14b345b95997f499a9d6daf2dde56f9c2bb5f1482ed5eb5",
	"0026_observability.sql":           "606cd05ab456d1aa374d1f4d4f17417328c835ec723e870cb6eb5b7cdb6657c0",
	"0027_questions_and_events.sql":    "0c322fb954723526552af05cbb9906af62ee1d7f7fadcbe89306f0f6c626e378",
	"0028_snapshot_specs.sql":          "e43f5a523db1a865edf92644154266c3be200cc6c68d1cf257c008a91b45c357",
	"0029_wallet_rpc.sql":              "07ba791b31dadda3f3483c9a6751e11d17dffa95e9e8d7da51fb3255bdb5f212",
	"0030_railgun_operations.sql":      "7506b52ff05ae5d1781aa5cbc8788decebfd8337b5059524a3007fbf25ee6141",
	"0031_wallet_browser_tor.sql":      "2503485f8f76bcf08cce70ea6d55796d69ca4f5b0c97d3cc2b02a0e1a91676e2",
	"0032_trading.sql":                 "a52c8d26feea4b4af1f7f35b74b7e29f0f75b7b58faa4c14c625a31d69f5a259",
	"0033_lending.sql":                 "1d164b88e394b0f7e9292f97d95769705a5305e24a10ac8a59a43169f2e8a0e7",
	"0034_staking.sql":                 "bd5930232aa9228b9972752485343ac8ff2e303324b30c790063f94ca530b254",
	"0035_flash.sql":                   "9dbe3dd751fc0827cd5f0c6233f8497e9b9d5c69c9fab9e75bc416b9a3ca11e2",
	"0036_bridge.sql":                  "bee69dce093fc5a69fc963d49945033babb71b18ca3fd6438544fecbae014593",
	"0037_destination_profiles.sql":    "a9024347af19a6a232e5a1a43902cda48ef3e575818341a1b783f02f9318886a",
	"0038_arbitrum_bridge.sql":         "c7c8454c6e6518409fb36d95471a4e5744e4cd046fbf29826043a2d610e3d4a7",
	"0039_gmx.sql":                     "bf6b9a53be17062ab6f5d7b2ef9bbd4d05dfa65a673173d813161c70d273696e",
	"0040_gmx_error.sql":               "ef779fb8efc56b248b6fbf06ea49dfaa75a6ac2c90127a8484858b4ff78a0f91",
	"0041_gmx_keeper_cursor.sql":       "9dd405fc926470a29b8a48b20f00d4a1e796da6e9cd4f4ea16688648847af027",
	"0042_uniswap_liquidity.sql":       "ce6ad5b8de696600f8e90cc096e2b4e5a90270b7c8a274160345ad43dc299a82",
	"0043_cards.sql":                   "0318f8195e62541596ec29a5fcb5326bb27c39b867ea329b2fe578626f0c606f",
	"0044_flash_chain.sql":             "dcc6bb62e9c951e965b02bf28643401c4201a43db552e2ed7db5965130c3b824",
	"0045_bridge_dest_hash.sql":        "0c93560c9e53075aed02773d5095ce22410ce43b5cfb0e5264cb788cd32664e6",
	"0046_contract_watcher.sql":        "76e9bb386d798ac6aaab1498a0d382e88568c62f401b867899fc9ed0846eda50",
	"0047_morpho.sql":                  "c2de31601b98d813196b4e6ccff9432ff814237865ee1e1dc2fe40cfe1e7d0ca",
	"0048_watch_activity.sql":          "555f54e378445e8e0dd59c7f6240bd79f75cb81372cf264375172376db2cd4ca",
	"0049_trade_slippage.sql":          "2f5c7670fab2e6d9fecd660a2ea0b9791a4dcafcfd1206be29ac30b7c0e51757",
	"0050_watch_expectations.sql":      "0e81539e66b15af339ccdc66b5262d676ff79870b51ff3abcf24500de0cee948",
	"0051_triggers_refs_events.sql":    "5e867307b672d947640dc266896bef70571dc93a92132fe82762b3f777cb144b",
	"0052_chain_profiles.sql":          "65ef302ca95451fddf4349f211fb14807a2cc9786ef78048fb36ff21605fac45",
	"0053_web_pages.sql":               "2b8283fb13a7f561ee2a837efee36e2528eaba14f7694a761522c8e16e9f21d5",
	"0054_memory_preferences.sql":      "60d5be0fc37282b712de191c7e47baab20fb27679c4d824adec6f221f64d3ae9",
	"0055_model_context_windows.sql":   "f202fb64cb24c8ff1b5e1a797ac22428fbbb6f05849df6e2e792e8bbcf6a49bd",
	"0056_turn_compaction.sql":         "f1d497d142a8c21edd8a29310492dbe5ec7b98fa56056f1ee46ac8a9dbd34955",
	"0057_x402_consent.sql":            "c10da45f8bff9ebea9d20d2f47a3151c54ea95c022fad28795344649643b01e5",
	"0058_x402_facilitator_set.sql":    "6b9ae52e1a22bbbdeb1e922e7dcd778102cbaec81bc3fb8712e5476c36be9444",
	"0059_x402_l2_grants.sql":          "bab8cc87f575aab70aab54d6cc8006b4502b37fa595d6ae83c634ba6c838202a",
	"0060_conversation_taint.sql":      "164d539a2e9ab136bd8a47037e2b17a059a020ccd6b3932a5a7bd30819b624eb",
	"0061_conversation_context.sql":    "3dca9a09c2d8e500d870ab7849bd628b63d9c943f018c989ab6b487bf91e0eb8",
	"0062_memory_notes.sql":            "4469867edb669b3d777acdd9c48eb7a2bbeec7ba5a0a8ca2c4515aea7d74f652",
	"0063_x402_fetch_path_consent.sql": "a7fc53f6dbcf6f9ec420b4d9b536c2356846ca28759996f798584f0d64f53561",
	"0064_probe_tests.sql":             "c5f7a4f4b351a8362982b595d37992be3516a4657dc6e996bf9575c43a452004",
	"0065_helios_custom_consensus.sql": "bd7feefeba1e7e2f1b6340e6b9eb34781669898b85788cb48aabdf8809c5b83a",
	"0066_memory_address_assets.sql":   "078fd4d371aa088c3d71e6326c8f2b35200826cefdecfbcdb202d5e503695be2",
	"0067_ui_preferences.sql":          "1ec8ffdf65ed2847219148c6021407e2113ac71c694e33d7698f97b3c4feffc0",
	"0068_contact_details.sql":         "3a5d0a1a2049ee171d1e0fb3422513fed3855a222d8668a164a17f0adff2a111",
	"0069_documents.sql":               "817af3ddf19079c4b3d6ad02c85e066fd8f8c61cd5f66ea27df44a18672b20ef",
	"0070_conversation_hosts.sql":      "9f97445715001c84306082c77d35c17e22c4dfe30e4a59f3163167567bc129cb",
	"0071_payment_offers.sql":          "3d9e3ce9b6cb18653549bb18c4448dbacf755c9bd10e5b1060872f684da1051b",
	"0072_watch_activity_fee.sql":      "755c23365400b7bdcde4b1628a266aef745a410e3302e8d9b3383d5589547353",
	"0073_railgun_chat_events.sql":     "f20a55673b7dea492508047ce8518d47ed302499d69c993f1f482214c804934c",
	"0074_owner_approvals.sql":         "09e081613ce567637535b3cb096feff1d728898d9b56f368ab1c62037efa7881",
	"0075_owner_nonce_walks.sql":       "8fcabd5b34695fb4dc0a04e4af010b0c81ae5c91472c3f9941f0a40d2d4972f7",
}

func TestShippedMigrationsAreUnchanged(t *testing.T) {
	if len(schemaMigrations) != len(shippedMigrations) {
		t.Fatalf("%d migrations registered, %d pinned: pin the new one", len(schemaMigrations), len(shippedMigrations))
	}
	for _, m := range schemaMigrations {
		data, err := migrationsFS.ReadFile(m.file)
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		if got, want := hex.EncodeToString(sum[:]), shippedMigrations[filepath.Base(m.file)]; got != want {
			t.Errorf("%s changed after it shipped (sha256 %s, pinned %s): add a new migration instead", m.file, got, want)
		}
	}
}

// TestMigrations10To13ApplyInAnyOrder opens databases that a build of one branch
// migrated: an early desktop build holds version 11 without 10, 12 and 13, a privacy build
// holds 10 and 12 without 11 and 13, a desktop build with Layer 2 holds 10 to 12 without 13,
// and a chain build holds 10, 11 and 13 without 12. Open applies the missing versions, and
// the schema of each one is there.
func TestMigrations10To13ApplyInAnyOrder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		missing []int
	}{
		{"desktop build", []int{10, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28}},
		{"privacy build", []int{11, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28}},
		{"desktop build with Layer 2", []int{13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28}},
		{"chain build", []int{12, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			dataDir := filepath.Join(t.TempDir(), "data")
			if err := os.MkdirAll(dataDir, 0o700); err != nil {
				t.Fatal(err)
			}
			dbPath := filepath.Join(dataDir, dbFileName)
			rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
			if err != nil {
				t.Fatal(err)
			}
			if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL)`); err != nil {
				t.Fatal(err)
			}
			for _, m := range schemaMigrations {
				// Versions after 28 postdate these builds, so Open applies them too.
				if slices.Contains(tc.missing, m.version) || m.version > 28 {
					continue
				}
				sqlBytes, err := migrationsFS.ReadFile(m.file)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := rawDB.ExecContext(ctx, string(sqlBytes)); err != nil {
					t.Fatalf("apply %s: %v", m.file, err)
				}
				if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, 1)`, m.version); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := rawDB.ExecContext(ctx, `
				INSERT INTO conversations (id, name, destination_fingerprint, destination_label, created_at_ms, updated_at_ms, next_handle_seq)
				VALUES ('c', 'old', 'fp', 'Local', 1, 1, 2);
				INSERT INTO vault_entries VALUES ('c', 1, '[ADDR_1]', 'trusted', 'address', '0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed', 1, '', 1);
				INSERT INTO egress_attempts (attempt_id, purpose, destination_label, correlation_id, started_at_ms, outcome)
				VALUES ('old', 'model', 'https://api.example', 'corr-old', 1, 'ok');
				INSERT INTO messages (id, conversation_id, seq, role, turn_id, text, status, created_at_ms, updated_at_ms)
				VALUES (1, 'c', 1, 'user', 't-old', 'send it to 0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed', 'complete', 1, 1),
				       (2, 'c', 2, 'assistant', 't-old', 'Done.', 'complete', 1, 1);
				INSERT INTO turns (id, conversation_id, user_message_id, assistant_message_id, turn_seq, state, config_hash, screened_user_text, created_at_ms, updated_at_ms)
				VALUES ('t-old', 'c', 1, 2, 1, 'answered', 'cfg', 'send it to [ADDR_1]', 1, 1);`); err != nil {
				t.Fatalf("seed: %v", err)
			}
			if err := rawDB.Close(); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod(dbPath, 0o600); err != nil {
				t.Fatal(err)
			}
			s, err := Open(ctx, dataDir)
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer s.Close()
			var applied []int
			rows, err := s.db.QueryContext(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
			if err != nil {
				t.Fatal(err)
			}
			for rows.Next() {
				var v int
				if err := rows.Scan(&v); err != nil {
					t.Fatal(err)
				}
				applied = append(applied, v)
			}
			if err := rows.Close(); err != nil {
				t.Fatal(err)
			}
			want := make([]int, 0, len(schemaMigrations))
			for _, m := range schemaMigrations {
				want = append(want, m.version)
			}
			if !slices.Equal(applied, want) {
				t.Fatalf("applied versions %v, want %v", applied, want)
			}
			for _, query := range []string{
				`SELECT tor_mode FROM settings`,                                                  // 10
				`SELECT sim_mode, helios_mode, localnet_port FROM execution_config`,              // 10
				`SELECT scope, party, request_bytes, summary FROM egress_attempts`,               // 11
				`SELECT seq, turn_id, grant_operation_id, kind, action_id FROM mandate_entries`,  // 11
				`SELECT alias_bindings FROM turns`,                                               // 12
				`SELECT watch_until_ms FROM dispatches`,                                          // 13
				`SELECT localnet_mode, localnet_fork_secret_ref FROM execution_config`,           // 13
				`SELECT handle, name FROM ens_names`,                                             // 13
				`SELECT kind, state FROM call_actions`,                                           // 13
				`SELECT id, kind, canonical_value, generic_role, meta_json FROM global_entities`, // 14
				`SELECT display_label, entity_id, source_origin, amount_meta FROM vault_entries`, // 14
				`SELECT json_fallback FROM model_connections`,                                    // 21
				`SELECT environment FROM turns`,                                                  // 22
				`SELECT conversation_id, probes FROM probe_budget`,                               // 23
				`SELECT id, conversation_id, turn_id, ref, snapshot, evidence FROM drafts`,       // 24
				`SELECT explain_only FROM conversations`,                                         // 25
				`SELECT id, status, scope_json FROM turn_questions`,                              // 26
				`SELECT id, kind, subject_id, after_turn_seq FROM conversation_events`,           // 26
				`SELECT hosted_follow_ups FROM settings`,                                         // 26
			} {
				if _, err := s.db.ExecContext(ctx, query); err != nil {
					t.Errorf("%s: %v", query, err)
				}
			}
			// Migration 0014 recreates vault_entries cleanly with no legacy backfill.
			if err := s.SaveVaultState(ctx, "c", 3, []VaultEntry{
				{ConversationID: "c", SeqNum: 1, Handle: "[ADDR_1]", TrustClass: VaultTrustTrusted, Kind: VaultKindAddress, CanonicalValue: "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", SourceOrigin: VaultOriginUser, TurnSeq: 1, CreatedAtMs: 1},
				{ConversationID: "c", SeqNum: 2, Handle: "[AMT_2]", TrustClass: VaultTrustTrusted, Kind: VaultKindAmount, CanonicalValue: "5", SourceOrigin: VaultOriginUser, TurnSeq: 2, CreatedAtMs: 2},
			}); err != nil {
				t.Errorf("vault state after the upgrade: %v", err)
			}
			next, entries, err := s.LoadVaultEntries(ctx, "c")
			if err != nil || len(entries) != 2 || entries[0].Handle != "[ADDR_1]" || entries[1].Kind != VaultKindAmount || next != 3 {
				t.Fatalf("vault after the upgrade = %d %+v %v", next, entries, err)
			}
			// The seeded egress row and turn row survive, and the turn has no binding records.
			var purpose, label, corr, outcome string
			if err := s.db.QueryRowContext(ctx, `SELECT purpose, destination_label, correlation_id, outcome FROM egress_attempts WHERE attempt_id = 'old'`).
				Scan(&purpose, &label, &corr, &outcome); err != nil || purpose != "model" || label != "https://api.example" || corr != "corr-old" || outcome != "ok" {
				t.Fatalf("egress row after the upgrade = %q %q %q %q, %v", purpose, label, corr, outcome, err)
			}
			turns, err := s.ListTurns(ctx, "c")
			if err != nil || len(turns) != 1 || turns[0].ID != "t-old" || turns[0].ScreenedUserText != "send it to [ADDR_1]" ||
				turns[0].State != TurnAnswered || turns[0].AssistantText != "Done." || len(turns[0].AliasBindings) != 0 || turns[0].Environment != "" {
				t.Fatalf("turns after the upgrade = %+v, %v", turns, err)
			}
			var raw string
			if err := s.db.QueryRowContext(ctx, `SELECT alias_bindings FROM turns WHERE id = 't-old'`).Scan(&raw); err != nil || raw != "[]" {
				t.Fatalf("alias_bindings after the upgrade = %q, %v", raw, err)
			}
		})
	}
}

// TestMigration0008AddsContactSourceToV7 opens a database that a build already migrated
// to version 7, with a saved contact, as on a machine that ran the first detector build.
func TestMigration0008AddsContactSourceToV7(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(dataDir, dbFileName)
	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(dbPath))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range schemaMigrations[:7] {
		sqlBytes, err := migrationsFS.ReadFile(m.file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rawDB.ExecContext(ctx, string(sqlBytes)); err != nil {
			t.Fatalf("apply %s: %v", m.file, err)
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, 1)`, m.version); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO contacts (id, label, label_key, address, confirmed_at_ms, created_at_ms)
		VALUES ('old', 'Bob', 'bob', '0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dbPath, 0o600); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open v7 db: %v", err)
	}
	defer s.Close()
	cs, err := s.ListContacts(ctx)
	if err != nil || len(cs) != 1 || cs[0].Source != "settings" {
		t.Fatalf("contacts after upgrade = %+v %v", cs, err)
	}
	if err := s.AddContact(ctx, Contact{ID: "new", Label: "Alice", LabelKey: "alice", Address: "0xE7f5dF00644c7b4fA4e2daae4Fa8965cCe4b33f5", ConfirmedAtMs: 2, CreatedAtMs: 2, Source: "chat"}); err != nil {
		t.Fatalf("chat contact after upgrade: %v", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO contacts (id, label, label_key, address, confirmed_at_ms, created_at_ms, source) VALUES ('bad', 'x', 'x', '0x0000000000000000000000000000000000000001', 1, 1, 'web')`); err == nil {
		t.Fatal("source accepted a value outside settings and chat")
	}
}

func TestMigration0014GlobalVaultAndCleanVaultEntries(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if err := s.CreateConversation(ctx, Conversation{ID: "c14", Name: "v14", CreatedAtMs: 1, UpdatedAtMs: 1}); err != nil {
		t.Fatal(err)
	}
	rows := []VaultEntry{
		{ConversationID: "c14", SeqNum: 1, Handle: "[MY_WALLET]", TrustClass: VaultTrustTrusted, Kind: VaultKindWallet, CanonicalValue: "0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed", DisplayLabel: "My Wallet", EntityID: "ent_w_00000001", SourceOrigin: VaultOriginUser, TurnSeq: 1, CreatedAtMs: 1},
		{ConversationID: "c14", SeqNum: 2, Handle: "[CONTACT_2]", TrustClass: VaultTrustTrusted, Kind: VaultKindContact, CanonicalValue: "0xE7f5dF00644c7b4fA4e2daae4Fa8965cCe4b33f5", DisplayLabel: "Mom", EntityID: "ent_c_00000002", SourceOrigin: VaultOriginContactBook, TurnSeq: 1, ContactID: "c-mom", CreatedAtMs: 2},
		{ConversationID: "c14", SeqNum: 3, Handle: "[NAME_3]", TrustClass: VaultTrustTrusted, Kind: VaultKindENSName, CanonicalValue: "alice.eth", DisplayLabel: "alice.eth", SourceOrigin: VaultOriginUser, TurnSeq: 1, CreatedAtMs: 3},
		{ConversationID: "c14", SeqNum: 4, Handle: "[AMT_4]", TrustClass: VaultTrustDerived, Kind: VaultKindAmount, CanonicalValue: "125.06 USDC", SourceOrigin: VaultOriginCalc, AmountMeta: `{"asset":"USDC","decimals":6,"origin":"derived"}`, TurnSeq: 2, CreatedAtMs: 4},
		{ConversationID: "c14", SeqNum: 5, Handle: "[PERSON_5]", TrustClass: VaultTrustAlias, Kind: VaultKindPerson, CanonicalValue: "bob", DisplayLabel: "Bob", SourceOrigin: VaultOriginUser, TurnSeq: 2, CreatedAtMs: 5},
		{ConversationID: "c14", SeqNum: 6, Handle: "[EMAIL_6]", TrustClass: VaultTrustAlias, Kind: VaultKindEmail, CanonicalValue: "", SourceOrigin: VaultOriginUser, TurnSeq: 2, CreatedAtMs: 6},
	}
	if err := s.SaveVaultState(ctx, "c14", 7, rows); err != nil {
		t.Fatalf("SaveVaultState: %v", err)
	}
	next, got, err := s.LoadVaultEntries(ctx, "c14")
	if err != nil || next != 7 || len(got) != len(rows) {
		t.Fatalf("LoadVaultEntries = (%d, %+v, %v)", next, got, err)
	}
	for _, badSQL := range []string{
		`INSERT INTO vault_entries VALUES ('c14', 10, '[LABEL_10]', 'alias', 'label', '', '', '', 'user', '', 1, '', 1)`,
		`INSERT INTO vault_entries VALUES ('c14', 11, '[CONTACT_ALIAS_11]', 'alias', 'contact_alias', 'mom', '', '', 'user', '', 1, '', 1)`,
		`INSERT INTO vault_entries VALUES ('c14', 12, '[WALLET_ALIAS_12]', 'alias', 'wallet_alias', 'work', '', '', 'user', '', 1, '', 1)`,
		`INSERT INTO vault_entries VALUES ('c14', 13, '[ADDR_13]', 'derived', 'address', '0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed', '', '', 'calc', '', 1, '', 1)`,
		`INSERT INTO vault_entries VALUES ('c14', 14, '[AMT_14]', 'trusted', 'amount', '5', '', '', 'user', 'not-json', 1, '', 1)`,
	} {
		if _, err := s.db.ExecContext(ctx, badSQL); err == nil {
			t.Errorf("expected CHECK constraint failure for %s", badSQL)
		}
	}
}

func TestMigration0019BackfillsContactsPreservesVaultAndReadsLegacyBindings(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	rawDB, apply := rawMigratedDB(t, dataDir)
	for _, m := range schemaMigrations[:18] {
		apply(shippedFile(t, m), m.version)
	}
	if _, err := rawDB.ExecContext(ctx, `
		INSERT INTO contacts (id, label, label_key, address, confirmed_at_ms, created_at_ms, source)
		VALUES ('c-mom', 'Mom', 'mom', '0xE7f5dF00644c7b4fA4e2daae4Fa8965cCe4b33f5', 10, 10, 'settings');
		INSERT INTO conversations (id, name, destination_fingerprint, destination_label, created_at_ms, updated_at_ms, next_handle_seq)
		VALUES ('conv-legacy', 'Old', 'fp', 'Local', 1, 1, 5);
		INSERT INTO vault_entries VALUES
			('conv-legacy', 1, '[CONTACT_1]', 'trusted', 'contact', '0xE7f5dF00644c7b4fA4e2daae4Fa8965cCe4b33f5', 1, 'c-mom', 1),
			('conv-legacy', 2, '[ADDR_2]', 'trusted', 'address', '0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed', 1, '', 2),
			('conv-legacy', 3, '[LABEL_3]', 'alias', 'label', '', 1, '', 3),
			('conv-legacy', 4, '[CONTACT_ALIAS_4]', 'alias', 'contact_alias', 'mom', 1, '', 4);
		INSERT INTO messages (id, conversation_id, seq, role, turn_id, text, status, created_at_ms, updated_at_ms)
		VALUES (1, 'conv-legacy', 1, 'user', 't-leg', 'Check Mom', 'complete', 1, 1),
		       (2, 'conv-legacy', 2, 'assistant', 't-leg', 'Checked.', 'complete', 1, 1);
		INSERT INTO turns (id, conversation_id, user_message_id, assistant_message_id, turn_seq, state, config_hash, screened_user_text, alias_bindings, created_at_ms, updated_at_ms)
		VALUES ('t-leg', 'conv-legacy', 1, 2, 1, 'answered', 'cfg', 'Check [CONTACT_ALIAS_4]', '[{"alias":"[CONTACT_ALIAS_4]","surface":"Mom","bound":"[CONTACT_1]","label":"Mom"},{"alias":"[WALLET_ALIAS_5]","surface":"my wallet","bound":"[MY_WALLET]"}]', 1, 1);
	`); err != nil {
		t.Fatalf("seed v18 db: %v", err)
	}
	closeRawDB(t, rawDB, dataDir)

	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("Open upgraded v18 db: %v", err)
	}
	defer s.Close()

	// Pre-existing contacts are backfilled into global_entities with generic role.
	ges, err := s.ListGlobalEntities(ctx, GlobalKindContact)
	if err != nil || len(ges) != 1 || ges[0].Label != "Mom" || ges[0].GenericRole != "mom" {
		t.Fatalf("backfilled global_entities = %+v, %v", ges, err)
	}
	// Non-legacy vault_entries survive; legacy alias rows are dropped.
	_, rows, err := s.LoadVaultEntries(ctx, "conv-legacy")
	if err != nil || len(rows) != 2 || rows[0].Handle != "[CONTACT_1]" || rows[0].EntityID != ges[0].ID || rows[1].Handle != "[ADDR_2]" {
		t.Fatalf("upgraded vault_entries = %+v, %v", rows, err)
	}
	// Old conversations with legacy alias_bindings_json still load cleanly.
	turns, err := s.ListTurns(ctx, "conv-legacy")
	if err != nil || len(turns) != 1 || len(turns[0].AliasBindings) != 2 {
		t.Fatalf("ListTurns legacy bindings = %+v, %v", turns, err)
	}
	// New writes still reject legacy alias bindings.
	if _, err := encodeAliasBindings([]AliasBinding{{Alias: "[CONTACT_ALIAS_1]", Bound: "[CONTACT_1]"}}); !errors.Is(err, ErrInvalidAliasBinding) {
		t.Fatalf("encodeAliasBindings(legacy) = %v, want ErrInvalidAliasBinding", err)
	}
}

// railgunBranchFile is a migration of desktop-ens-x402-railgun from before its merge with
// feat/chain, kept in testdata (see railgunBranchVersions).
func railgunBranchFile(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", "railgun_branch_migrations", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// railgunBranchFiles are that branch's versions 10 to 18, in order.
var railgunBranchFiles = []string{
	"0010_fynd_url.sql", "0011_swap_route.sql", "0012_helpers.sql", "0013_simulator_default_on.sql",
	"0014_ens_resolutions.sql", "0015_x402_payments.sql", "0016_railgun.sql", "0017_railgun_engine.sql",
	"0018_railgun_enabled.sql",
}

// rawMigratedDB creates a database at dataDir with schema_migrations and returns an apply
// function that runs one SQL text and records it under version.
func rawMigratedDB(t *testing.T, dataDir string) (*sql.DB, func(sqlText string, version int)) {
	t.Helper()
	ctx := context.Background()
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	rawDB, err := sql.Open("sqlite", buildSQLiteDSN(filepath.Join(dataDir, dbFileName)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, applied_at_ms INTEGER NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	return rawDB, func(sqlText string, version int) {
		t.Helper()
		if _, err := rawDB.ExecContext(ctx, sqlText); err != nil {
			t.Fatalf("apply version %d: %v", version, err)
		}
		if _, err := rawDB.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, 1)`, version); err != nil {
			t.Fatal(err)
		}
	}
}

func closeRawDB(t *testing.T, rawDB *sql.DB, dataDir string) {
	t.Helper()
	if err := rawDB.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dataDir, dbFileName), 0o600); err != nil {
		t.Fatal(err)
	}
}

func shippedFile(t *testing.T, m migration) string {
	t.Helper()
	data, err := migrationsFS.ReadFile(m.file)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func allVersions() []int {
	out := make([]int, 0, len(schemaMigrations))
	for _, m := range schemaMigrations {
		out = append(out, m.version)
	}
	return out
}

// schemaShape lists every table's columns (name, type, not null, default, key) and every
// index name, so two databases can be compared regardless of how they got there.
func schemaShape(t *testing.T, s *Store) []string {
	t.Helper()
	ctx := context.Background()
	rows, err := s.db.QueryContext(ctx, `SELECT type, name, tbl_name FROM sqlite_master
		WHERE name NOT LIKE 'sqlite_%' AND type IN ('table', 'index') ORDER BY type, name`)
	if err != nil {
		t.Fatal(err)
	}
	type obj struct{ kind, name, table string }
	var objs []obj
	for rows.Next() {
		var o obj
		if err := rows.Scan(&o.kind, &o.name, &o.table); err != nil {
			t.Fatal(err)
		}
		objs = append(objs, o)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, o := range objs {
		out = append(out, o.kind+" "+o.name+" on "+o.table)
		if o.kind != "table" {
			continue
		}
		cols, err := s.db.QueryContext(ctx, `SELECT name, type, "notnull", coalesce(dflt_value, ''), pk FROM pragma_table_info(?)`, o.name)
		if err != nil {
			t.Fatal(err)
		}
		for cols.Next() {
			var name, typ, dflt string
			var notNull, pk int
			if err := cols.Scan(&name, &typ, &notNull, &dflt, &pk); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprintf("  %s.%s %s notnull=%d default=%s pk=%d", o.name, name, typ, notNull, dflt, pk))
		}
		if err := cols.Close(); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

func freshSchemaShape(t *testing.T) []string {
	t.Helper()
	s, err := Open(context.Background(), filepath.Join(t.TempDir(), "fresh"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	return schemaShape(t, s)
}

// TestOpenRenumbersSwapBranchMigrations covers a database written by a
// desktop-swap-v2 build from before merge 29b445d: it ran fynd_url, swap_route,
// helpers and simulator_default_on as versions 7 to 10, and has no contacts.
// renumberSwapBranchMigrations moves them to 10 to 13 and repairRailgunBranchMigrations
// then drops them, so the database ends with the merged schema.
func TestOpenRenumbersSwapBranchMigrations(t *testing.T) {
	want := freshSchemaShape(t)
	branch := railgunBranchFiles[:4]
	for applied := 1; applied <= len(branch); applied++ {
		t.Run(fmt.Sprintf("branch_versions_7_to_%d", 6+applied), func(t *testing.T) {
			ctx := context.Background()
			dataDir := filepath.Join(t.TempDir(), "data")
			rawDB, apply := rawMigratedDB(t, dataDir)
			for _, m := range schemaMigrations[:6] {
				apply(shippedFile(t, m), m.version)
			}
			for i, name := range branch[:applied] {
				apply(railgunBranchFile(t, name), 7+i)
			}
			closeRawDB(t, rawDB, dataDir)

			s, err := Open(ctx, dataDir)
			if err != nil {
				t.Fatalf("Open swap-branch db: %v", err)
			}
			defer s.Close()
			if got := appliedVersions(t, s); !slices.Equal(got, allVersions()) {
				t.Fatalf("applied versions %v, want %v", got, allVersions())
			}
			if cs, err := s.ListContacts(ctx); err != nil || len(cs) != 0 {
				t.Fatalf("contacts after repair = %+v %v", cs, err)
			}
			if got := schemaShape(t, s); !slices.Equal(got, want) {
				t.Fatalf("schema after repair differs from a fresh database:\n got %q\nwant %q", got, want)
			}
		})
	}
}

func tradingMigration(t *testing.T) migration {
	t.Helper()
	for _, m := range schemaMigrations {
		if m.file == "migrations/0032_trading.sql" {
			return m
		}
	}
	t.Fatal("no trading migration")
	return migration{}
}

// TestOpenRefusesEarlierDefiBuild refuses databases that earlier builds of the DeFi branch
// (PR #22) wrote, before any migration runs, and still opens a fresh database.
func TestOpenRefusesEarlierDefiBuild(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(apply func(string, int)){
		// The DeFi migrations recorded from version 28, before desktop shipped 0028.
		"trading_as_version_28": func(apply func(string, int)) { apply(shippedFile(t, tradingMigration(t)), 28) },
		// The numbering from 29, before desktop shipped 0029 to 0031.
		"trading_as_version_29": func(apply func(string, int)) {
			apply(shippedFile(t, schemaMigrations[27]), 28)
			apply(shippedFile(t, tradingMigration(t)), 29)
		},
		// The numbering that held the Uniswap V4 tables and the GMX chat status table.
		"v4_orders":       func(apply func(string, int)) { apply(`CREATE TABLE v4_orders (operation TEXT PRIMARY KEY)`, 38) },
		"gmx_chat_status": func(apply func(string, int)) { apply(`CREATE TABLE gmx_chat_status (operation TEXT PRIMARY KEY)`, 44) },
	}
	for name, earlier := range cases {
		t.Run(name, func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), "data")
			rawDB, apply := rawMigratedDB(t, dataDir)
			for _, m := range schemaMigrations[:27] {
				apply(shippedFile(t, m), m.version)
			}
			earlier(apply)
			closeRawDB(t, rawDB, dataDir)
			if s, err := Open(ctx, dataDir); !errors.Is(err, ErrEarlierDefiBuild) {
				if s != nil {
					s.Close()
				}
				t.Fatalf("Open = %v, want ErrEarlierDefiBuild", err)
			}
		})
	}
	s, err := Open(ctx, filepath.Join(t.TempDir(), "data"))
	if err != nil {
		t.Fatalf("fresh database: %v", err)
	}
	s.Close()
}

// TestOpenRefusesEarlierContextBuild refuses a database that a build of the conversation
// context branch wrote before its rebase, which recorded the conversation_context table at
// version 57, and opens one that the final list migrated.
func TestOpenRefusesEarlierContextBuild(t *testing.T) {
	ctx := context.Background()
	var convContext migration
	for _, m := range schemaMigrations {
		if m.file == "migrations/0061_conversation_context.sql" {
			convContext = m
		}
	}
	if convContext.version != 61 {
		t.Fatalf("conversation context migration = %+v", convContext)
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	rawDB, apply := rawMigratedDB(t, dataDir)
	for _, m := range schemaMigrations[:56] {
		apply(shippedFile(t, m), m.version)
	}
	apply(shippedFile(t, convContext), 57)
	closeRawDB(t, rawDB, dataDir)
	if s, err := Open(ctx, dataDir); !errors.Is(err, ErrEarlierContextBuild) {
		if s != nil {
			s.Close()
		}
		t.Fatalf("Open = %v, want ErrEarlierContextBuild", err)
	}

	dataDir = filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("fresh database: %v", err)
	}
	s.Close()
	if s, err = Open(ctx, dataDir); err != nil {
		t.Fatalf("reopen a migrated database: %v", err)
	}
	s.Close()
}

// TestOpenRefusesEarlierWebBuild refuses databases that builds of the web pages and memory
// branch wrote before its rebase on the DeFi domains, and opens one that the final list
// migrated.
func TestOpenRefusesEarlierWebBuild(t *testing.T) {
	ctx := context.Background()
	web := func(name string) migration {
		for _, m := range schemaMigrations {
			if m.file == "migrations/"+name {
				return m
			}
		}
		t.Fatalf("no migration %s", name)
		return migration{}
	}
	ours := []migration{web("0053_web_pages.sql"), web("0054_memory_preferences.sql"), web("0055_model_context_windows.sql"), web("0056_turn_compaction.sql")}
	cases := map[string]int{
		// The numbering from 29, before the branch took in PR #29.
		"from_29": 28,
		// The numbering from 32, after PR #29 and before the DeFi domains.
		"from_32": 31,
	}
	for name, last := range cases {
		t.Run(name, func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), "data")
			rawDB, apply := rawMigratedDB(t, dataDir)
			for _, m := range schemaMigrations[:last] {
				apply(shippedFile(t, m), m.version)
			}
			for i, m := range ours {
				apply(shippedFile(t, m), last+1+i)
			}
			closeRawDB(t, rawDB, dataDir)
			if s, err := Open(ctx, dataDir); !errors.Is(err, ErrEarlierWebBuild) {
				if s != nil {
					s.Close()
				}
				t.Fatalf("Open = %v, want ErrEarlierWebBuild", err)
			}
		})
	}
	dataDir := filepath.Join(t.TempDir(), "data")
	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("fresh database: %v", err)
	}
	s.Close()
	if s, err = Open(ctx, dataDir); err != nil {
		t.Fatalf("reopen a migrated database: %v", err)
	}
	s.Close()
}

// TestOpenRepairsRailgunBranchDatabase opens databases that desktop-ens-x402-railgun
// builds wrote before the merge, at each of that branch's versions 10 to 18. Open applies
// the merged numbering, keeps the rows, carries the bundled helper settings into the modes
// of migration 10, and ends with the schema of a fresh database.
func TestOpenRepairsRailgunBranchDatabase(t *testing.T) {
	want := freshSchemaShape(t)
	for applied := 1; applied <= len(railgunBranchFiles); applied++ {
		t.Run(fmt.Sprintf("branch_versions_10_to_%d", 9+applied), func(t *testing.T) {
			ctx := context.Background()
			dataDir := filepath.Join(t.TempDir(), "data")
			rawDB, apply := rawMigratedDB(t, dataDir)
			for _, m := range schemaMigrations[:9] {
				apply(shippedFile(t, m), m.version)
			}
			for i, name := range railgunBranchFiles[:applied] {
				apply(railgunBranchFile(t, name), 10+i)
			}
			if _, err := rawDB.ExecContext(ctx, `
				INSERT INTO conversations (id, name, destination_fingerprint, destination_label, created_at_ms, updated_at_ms, next_handle_seq)
				VALUES ('c', 'old', 'fp', 'Local', 1, 1, 2);
				INSERT INTO vault_entries VALUES ('c', 1, '[ADDR_1]', 'trusted', 'address', '0x5aAeb6053F3E94C9b9A09f33669435E7Ef1BeAed', 1, '', 1);
				INSERT OR IGNORE INTO execution_config (id, sim_anvil_url, allow_rpc_simulation_fallback, rpc_light_client, search_url)
				VALUES (1, '', 0, 0, '');`); err != nil {
				t.Fatalf("seed: %v", err)
			}
			helpers := applied >= 3
			if helpers {
				// The branch also saved its bundled Tor's address as the Tor address.
				if _, err := rawDB.ExecContext(ctx, `UPDATE execution_config SET tor_bundled = 1, helios_enabled = 1 WHERE id = 1;
					UPDATE settings SET tor_socks_addr = '127.0.0.1:19050'`); err != nil {
					t.Fatal(err)
				}
			}
			if applied >= 4 {
				// The branch's migration 13 turned on its bundled Anvil at this URL.
				if _, err := rawDB.ExecContext(ctx, `UPDATE execution_config SET anvil_bundled = 1, sim_anvil_url = 'http://127.0.0.1:18545' WHERE id = 1`); err != nil {
					t.Fatal(err)
				}
			}
			railgun := applied >= 7
			if railgun {
				if _, err := rawDB.ExecContext(ctx, `
					INSERT INTO vault_entries VALUES ('c', 2, '[ZK_ADDR_2]', 'trusted', 'zk_address', '0zk1example', 1, '', 1);
					UPDATE conversations SET next_handle_seq = 3 WHERE id = 'c';`); err != nil {
					t.Fatalf("seed zk row: %v", err)
				}
			}
			closeRawDB(t, rawDB, dataDir)

			s, err := Open(ctx, dataDir)
			if err != nil {
				t.Fatalf("Open railgun-branch db: %v", err)
			}
			defer s.Close()
			if got := appliedVersions(t, s); !slices.Equal(got, allVersions()) {
				t.Fatalf("applied versions %v, want %v", got, allVersions())
			}
			if got := schemaShape(t, s); !slices.Equal(got, want) {
				t.Fatalf("schema after repair differs from a fresh database:\n got %q\nwant %q", got, want)
			}
			var simMode, simURL, heliosMode, torMode string
			if err := s.db.QueryRowContext(ctx, `SELECT sim_mode, sim_anvil_url, helios_mode FROM execution_config WHERE id = 1`).
				Scan(&simMode, &simURL, &heliosMode); err != nil {
				t.Fatal(err)
			}
			if err := s.db.QueryRowContext(ctx, `SELECT tor_mode FROM settings`).Scan(&torMode); err != nil {
				t.Fatal(err)
			}
			wantHelper := "off"
			if helpers {
				wantHelper = "included"
			}
			if simMode != "included" || simURL != "" || heliosMode != wantHelper || torMode != wantHelper {
				t.Fatalf("modes after repair: sim %q %q, helios %q, tor %q", simMode, simURL, heliosMode, torMode)
			}
			wantRows := 1
			if railgun {
				wantRows = 2
			}
			if _, err := s.db.ExecContext(ctx, `INSERT INTO vault_entries (conversation_id, seq_num, handle, trust_class, kind, canonical_value, turn_seq, contact_id, created_at_ms) VALUES ('c', 9, '[AMT_9]', 'trusted', 'amount', '5', 2, '', 2)`); err != nil {
				t.Fatalf("typed amount row after the repair: %v", err)
			}
			if _, err := s.db.ExecContext(ctx, `INSERT INTO vault_entries (conversation_id, seq_num, handle, trust_class, kind, canonical_value, turn_seq, contact_id, created_at_ms) VALUES ('c', 10, '[ZK_ADDR_10]', 'trusted', 'zk_address', '0zk1other', 2, '', 2)`); err != nil {
				t.Fatalf("zk row after the repair: %v", err)
			}
			var n int
			if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM vault_entries WHERE seq_num < 9`).Scan(&n); err != nil || n != wantRows {
				t.Fatalf("vault rows kept = %d %v, want %d", n, err, wantRows)
			}
		})
	}
}

// TestOpenRepairsUnknownRailgunBranchLayout refuses a database with version 10 and no
// sim_mode column that also holds a version the branch never had.
func TestOpenRepairsUnknownRailgunBranchLayout(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	rawDB, apply := rawMigratedDB(t, dataDir)
	for _, m := range schemaMigrations[:9] {
		apply(shippedFile(t, m), m.version)
	}
	apply(railgunBranchFile(t, railgunBranchFiles[0]), 10)
	apply("SELECT 1", 19)
	closeRawDB(t, rawDB, dataDir)
	if s, err := Open(ctx, dataDir); err == nil {
		s.Close()
		t.Fatal("Open accepted an unknown migration layout")
	}
}

// TestOpenLeavesMergedNumberingAlone checks the repair does not touch a
// database already on the merged numbering.
func TestOpenLeavesMergedNumberingAlone(t *testing.T) {
	ctx := context.Background()
	dataDir := filepath.Join(t.TempDir(), "data")
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		t.Fatal(err)
	}
	s, err := Open(ctx, dataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err = Open(ctx, dataDir)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s.Close()
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil || n != len(schemaMigrations) {
		t.Fatalf("schema_migrations rows = %d %v", n, err)
	}
}
