package report

import (
	"context"
	"fmt"
	"io"
	"strconv"
	"strings"

	ostore "accesslayer/internal/observe/store"
	"accesslayer/internal/turntrace"
)

// DefaultLimit is how many turns a list prints without --limit.
const DefaultLimit = 20

// ListOptions select the turns of a list.
type ListOptions struct {
	// ConversationID keeps the turns of one conversation; empty keeps every turn.
	ConversationID string
	// Limit is the most turns the list holds; zero means DefaultLimit.
	Limit int
	// FailuresOnly drops the turns that carry no signal.
	FailuresOnly bool
}

// List is one line for each turn, newest first. Its JSON field order is the struct order.
type List struct {
	SchemaVersion int        `json:"schema_version"`
	Kind          string     `json:"kind"`
	Database      Database   `json:"database"`
	Turns         []ListTurn `json:"turns"`
}

// Database describes the database a report read.
type Database struct {
	// Migration is the newest migration the database records.
	Migration   int  `json:"migration"`
	Diagnostics bool `json:"diagnostics"`
}

// ListTurn is one turn of a list.
type ListTurn struct {
	ID             string `json:"id"`
	ConversationID string `json:"conversation_id"`
	TurnSeq        int    `json:"turn_seq"`
	CreatedAtMs    int64  `json:"created_at_ms"`
	State          string `json:"state"`
	Class          string `json:"class"`
	// FirstSignal is the first signal of the diagnosis, null for a turn with none.
	FirstSignal *turntrace.Signal `json:"first_signal"`
	Signals     int               `json:"signals"`
	ModelID     string            `json:"model_id"`
	ProfileName string            `json:"profile_name"`
	PrivacyMode string            `json:"privacy_mode"`
}

// BuildList traces the turns of r newest first until the list holds opts.Limit turns.
func BuildList(ctx context.Context, r *ostore.Reader, opts ListOptions) (List, error) {
	limit := opts.Limit
	if limit <= 0 {
		limit = DefaultLimit
	}
	out := List{SchemaVersion: SchemaVersion, Kind: KindList, Database: Database{Migration: r.Migration(), Diagnostics: r.Diagnostics()}, Turns: []ListTurn{}}
	refs, err := r.ListTurnRefs(ctx, opts.ConversationID)
	if err != nil {
		return List{}, err
	}
	for _, ref := range refs {
		if len(out.Turns) == limit {
			break
		}
		t, err := LoadTrace(ctx, r, ref.ID, turntrace.Structural)
		if err != nil {
			return List{}, fmt.Errorf("turn %s: %w", ref.ID, err)
		}
		if opts.FailuresOnly && len(t.Diagnosis.Signals) == 0 {
			continue
		}
		lt := ListTurn{
			ID: t.Turn.ID, ConversationID: t.Turn.ConversationID, TurnSeq: t.Turn.TurnSeq, CreatedAtMs: t.Turn.CreatedAtMs,
			State: t.Turn.State, Class: t.Diagnosis.Class, Signals: len(t.Diagnosis.Signals),
			ModelID: t.Config.ModelID, ProfileName: t.Turn.ProfileName, PrivacyMode: t.Turn.PrivacyMode,
		}
		if len(t.Diagnosis.Signals) > 0 {
			s := t.Diagnosis.Signals[0]
			lt.FirstSignal = &s
		}
		out.Turns = append(out.Turns, lt)
	}
	return out, nil
}

func firstSignalText(t ListTurn) string {
	if t.FirstSignal == nil {
		return dash
	}
	return signalRef(*t.FirstSignal)
}

// ListText writes one line for each turn under a header.
func ListText(w io.Writer, l List) error {
	var b strings.Builder
	fmt.Fprintf(&b, "database migration %d, diagnostics %s; %d turns, newest first\n", l.Database.Migration, yesNo(l.Database.Diagnostics), len(l.Turns))
	if len(l.Turns) > 0 {
		rows := [][]string{{"turn", "conversation", "#", "state", "class", "first signal", "model", "profile", "mode"}}
		for _, t := range l.Turns {
			rows = append(rows, []string{t.ID, t.ConversationID, strconv.Itoa(t.TurnSeq), orDash(t.State), t.Class, firstSignalText(t),
				orDash(t.ModelID), orDash(t.ProfileName), orDash(t.PrivacyMode)})
		}
		writeTable(&b, "", rows)
	}
	_, err := io.WriteString(w, b.String())
	return err
}

// ListBrief is the short form of a list, at most BriefListCap bytes.
func ListBrief(l List) string {
	head := []string{fmt.Sprintf("turns=%d migration=%d diagnostics=%t", len(l.Turns), l.Database.Migration, l.Database.Diagnostics)}
	items := make([]string, 0, len(l.Turns))
	for _, t := range l.Turns {
		items = append(items, fmt.Sprintf("%s %s #%d %s %s %s", t.ID, t.ConversationID, t.TurnSeq, orDash(t.State), t.Class, firstSignalText(t)))
	}
	return capLines(BriefListCap, head, items)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}
