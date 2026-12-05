package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// The three tables of the flight recorder (migration 26) hold structural data only. A nil
// pointer field is a NULL column: a value the app did not measure or the provider did not
// report. A zero is a measured zero.

// ConfigSnapshot is one config_snapshots row: the four inputs of turns.config_hash
// (turn.ConfigHash), the model ID that the destination fingerprint fixes, and optionally
// the static Spec of every catalog tool (migration 28).
type ConfigSnapshot struct {
	ConfigHash             string
	SystemPrompt           string
	CatalogJSON            string
	SpecsJSON              string
	Wire                   string
	DestinationFingerprint string
	ModelID                string
	CreatedAtMs            int64
}

// TurnDiagnostics is one turn_diagnostics row: the per-turn facts that shape the loop.
type TurnDiagnostics struct {
	TriggerKind     string
	PrivacyMode     string
	ProfileName     string
	BuildRevision   string
	Stream          bool
	ExplainOnly     bool
	MaxModelSteps   int
	MaxToolCalls    int
	MaxCallsPerStep int
	IngressMs       *int64
	ScreenMs        *int64
	ProbeCountEnd   *int
}

// NewTurnDiagnostics is what StartTurn records for diagnostics next to a turn. StartTurn keys
// the snapshot by NewTurn.ConfigHash and stamps it with the turn's time, so it ignores
// Snapshot.ConfigHash and Snapshot.CreatedAtMs.
type NewTurnDiagnostics struct {
	Turn     TurnDiagnostics
	Snapshot ConfigSnapshot
	// Budgets, when set, gives the step and call budgets that the turn runs with from the
	// follow-ups that its start claimed. StartTurn calls it once in its transaction, after it
	// claims them, and records what it returns in place of Turn.MaxModelSteps and
	// Turn.MaxToolCalls.
	Budgets func(claimed []Event) (maxModelSteps, maxToolCalls int)
}

// StepDiagnostics is one step_diagnostics row. A model step fills the fields from TTFTMs to
// BudgetNotice; a tool step fills PolicyTraceJSON. An empty string is a NULL column.
type StepDiagnostics struct {
	TTFTMs            *int64
	RetryCount        *int
	FinishReason      string
	CacheReadTokens   *int
	RequestBytes      *int
	RequestDigest     string
	PrefixReusedBytes *int
	PrefixBreakIndex  *int
	BudgetNotice      *bool
	PolicyTraceJSON   string
	ContextWindow     *int
}

// insertTurnDiagnosticsTx writes the snapshot, first writer wins, and the turn's row. The
// hash fixes every column of a snapshot, so a second insert of one hash changes nothing,
// except backfilling specs_json when a pre-migration-28 snapshot lacked it.
func insertTurnDiagnosticsTx(ctx context.Context, tx *sql.Tx, turnID, configHash string, nowMs int64, d NewTurnDiagnostics) error {
	s := d.Snapshot
	if _, err := tx.ExecContext(ctx, `
		INSERT OR IGNORE INTO config_snapshots (config_hash, system_prompt, catalog_json, specs_json, wire, destination_fingerprint, model_id, created_at_ms)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, configHash, s.SystemPrompt, s.CatalogJSON, nullableText(s.SpecsJSON), s.Wire, s.DestinationFingerprint, s.ModelID, nowMs); err != nil {
		return fmt.Errorf("store: insert config snapshot: %w", err)
	}
	if s.SpecsJSON != "" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE config_snapshots SET specs_json = ? WHERE config_hash = ? AND specs_json IS NULL
		`, s.SpecsJSON, configHash); err != nil {
			return fmt.Errorf("store: backfill config snapshot specs: %w", err)
		}
	}
	t := d.Turn
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO turn_diagnostics (turn_id, trigger_kind, privacy_mode, profile_name, build_revision, stream, explain_only,
			max_model_steps, max_tool_calls, max_calls_per_step, ingress_ms, screen_ms, probe_count_end)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, turnID, t.TriggerKind, t.PrivacyMode, t.ProfileName, t.BuildRevision, t.Stream, t.ExplainOnly,
		t.MaxModelSteps, t.MaxToolCalls, t.MaxCallsPerStep, nullable(t.IngressMs), nullable(t.ScreenMs), nullable(t.ProbeCountEnd)); err != nil {
		return fmt.Errorf("store: insert turn diagnostics: %w", err)
	}
	return nil
}

func insertStepDiagnosticsTx(ctx context.Context, tx *sql.Tx, turnID string, n int, d StepDiagnostics) error {
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO step_diagnostics (turn_id, n, ttft_ms, retry_count, finish_reason, cache_read_tokens, request_bytes,
			request_digest, prefix_reused_bytes, prefix_break_index, budget_notice, policy_trace_json, context_window)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, turnID, n, nullable(d.TTFTMs), nullable(d.RetryCount), nullableText(d.FinishReason), nullable(d.CacheReadTokens),
		nullable(d.RequestBytes), nullableText(d.RequestDigest), nullable(d.PrefixReusedBytes), nullable(d.PrefixBreakIndex),
		nullable(d.BudgetNotice), nullableText(d.PolicyTraceJSON), nullable(d.ContextWindow)); err != nil {
		return fmt.Errorf("store: insert step diagnostics: %w", err)
	}
	return nil
}

// nullable is the column value of p: NULL for nil, else the value.
func nullable[T any](p *T) any {
	if p == nil {
		return nil
	}
	return *p
}

// GetConfigSnapshot returns the snapshot of a config hash, or ErrNotFound. On a database
// from before migration 28 (no specs_json column), SpecsJSON stays empty.
func (s *Store) GetConfigSnapshot(ctx context.Context, configHash string) (ConfigSnapshot, error) {
	var hasSpecs int
	if err := s.db.QueryRowContext(ctx, `
		SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'config_snapshots' AND sql LIKE '%specs_json%'
	`).Scan(&hasSpecs); err != nil {
		return ConfigSnapshot{}, err
	}
	var c ConfigSnapshot
	var err error
	if hasSpecs > 0 {
		err = s.db.QueryRowContext(ctx, `
			SELECT config_hash, system_prompt, catalog_json, COALESCE(specs_json, ''), wire, destination_fingerprint, model_id, created_at_ms
			FROM config_snapshots WHERE config_hash = ?
		`, configHash).Scan(&c.ConfigHash, &c.SystemPrompt, &c.CatalogJSON, &c.SpecsJSON, &c.Wire, &c.DestinationFingerprint, &c.ModelID, &c.CreatedAtMs)
	} else {
		err = s.db.QueryRowContext(ctx, `
			SELECT config_hash, system_prompt, catalog_json, wire, destination_fingerprint, model_id, created_at_ms
			FROM config_snapshots WHERE config_hash = ?
		`, configHash).Scan(&c.ConfigHash, &c.SystemPrompt, &c.CatalogJSON, &c.Wire, &c.DestinationFingerprint, &c.ModelID, &c.CreatedAtMs)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return ConfigSnapshot{}, ErrNotFound
	}
	return c, err
}

// GetTurnDiagnostics returns the diagnostics row of a turn, or ErrNotFound for a turn that
// has none, such as a turn from before migration 26.
func (s *Store) GetTurnDiagnostics(ctx context.Context, turnID string) (TurnDiagnostics, error) {
	var d TurnDiagnostics
	var ingress, screen, probes sql.NullInt64
	err := s.db.QueryRowContext(ctx, `
		SELECT trigger_kind, privacy_mode, profile_name, build_revision, stream, explain_only,
			max_model_steps, max_tool_calls, max_calls_per_step, ingress_ms, screen_ms, probe_count_end
		FROM turn_diagnostics WHERE turn_id = ?
	`, turnID).Scan(&d.TriggerKind, &d.PrivacyMode, &d.ProfileName, &d.BuildRevision, &d.Stream, &d.ExplainOnly,
		&d.MaxModelSteps, &d.MaxToolCalls, &d.MaxCallsPerStep, &ingress, &screen, &probes)
	if errors.Is(err, sql.ErrNoRows) {
		return TurnDiagnostics{}, ErrNotFound
	}
	if err != nil {
		return TurnDiagnostics{}, err
	}
	d.IngressMs, d.ScreenMs = int64Ptr(ingress), int64Ptr(screen)
	d.ProbeCountEnd = intPtr(probes)
	return d, nil
}

// ListStepDiagnostics returns the diagnostics rows of a turn's steps by step number. A step
// with no row is absent. On a database from before migration 57 (no context_window column),
// ContextWindow stays nil.
func (s *Store) ListStepDiagnostics(ctx context.Context, turnID string) (map[int]StepDiagnostics, error) {
	var hasWindow int
	if err := s.db.QueryRowContext(ctx, `
		SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name = 'step_diagnostics' AND sql LIKE '%context_window%'
	`).Scan(&hasWindow); err != nil {
		return nil, err
	}
	query := `
		SELECT n, ttft_ms, retry_count, COALESCE(finish_reason, ''), cache_read_tokens, request_bytes,
			COALESCE(request_digest, ''), prefix_reused_bytes, prefix_break_index, budget_notice, COALESCE(policy_trace_json, ''), NULL
		FROM step_diagnostics WHERE turn_id = ? ORDER BY n ASC
	`
	if hasWindow > 0 {
		query = `
			SELECT n, ttft_ms, retry_count, COALESCE(finish_reason, ''), cache_read_tokens, request_bytes,
				COALESCE(request_digest, ''), prefix_reused_bytes, prefix_break_index, budget_notice, COALESCE(policy_trace_json, ''), context_window
			FROM step_diagnostics WHERE turn_id = ? ORDER BY n ASC
		`
	}
	rows, err := s.db.QueryContext(ctx, query, turnID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[int]StepDiagnostics)
	for rows.Next() {
		var n int
		var d StepDiagnostics
		var ttft, retries, cached, reqBytes, reused, breakAt, notice, ctxWindow sql.NullInt64
		if err := rows.Scan(&n, &ttft, &retries, &d.FinishReason, &cached, &reqBytes,
			&d.RequestDigest, &reused, &breakAt, &notice, &d.PolicyTraceJSON, &ctxWindow); err != nil {
			return nil, err
		}
		d.TTFTMs = int64Ptr(ttft)
		d.RetryCount, d.CacheReadTokens, d.RequestBytes = intPtr(retries), intPtr(cached), intPtr(reqBytes)
		d.PrefixReusedBytes, d.PrefixBreakIndex = intPtr(reused), intPtr(breakAt)
		d.ContextWindow = intPtr(ctxWindow)
		if notice.Valid {
			b := notice.Int64 == 1
			d.BudgetNotice = &b
		}
		out[n] = d
	}
	return out, rows.Err()
}

func int64Ptr(v sql.NullInt64) *int64 {
	if !v.Valid {
		return nil
	}
	return &v.Int64
}

func intPtr(v sql.NullInt64) *int {
	if !v.Valid {
		return nil
	}
	n := int(v.Int64)
	return &n
}

// ProbeCount returns the probe counter of a conversation (probe_budget): 0 when the
// conversation never charged a probe.
func (s *Store) ProbeCount(ctx context.Context, conversationID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT probes FROM probe_budget WHERE conversation_id = ?`, conversationID).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// SetProbeCountEnd records the probe counter of a turn's conversation after the turn. A turn
// without a diagnostics row is ErrNotFound.
func (s *Store) SetProbeCountEnd(ctx context.Context, turnID string, probes int) error {
	res, err := s.db.ExecContext(ctx, `UPDATE turn_diagnostics SET probe_count_end = ? WHERE turn_id = ?`, probes, turnID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}
