// Command inspect is the offline inspector of the agent loop
// (docs/design/observability-replay.md, Section 7). It reads a database read-only and lists,
// shows, replays, clusters and compares turns. It opens no socket and runs no process.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	ohtml "accesslayer/internal/observe/html"
	"accesslayer/internal/observe/replay"
	"accesslayer/internal/observe/report"
	ostore "accesslayer/internal/observe/store"
	"accesslayer/internal/observe/tripwire"
	"accesslayer/internal/turntrace"
)

const usage = `usage: inspect <command> [arguments] [flags]

commands:
  list     [--conversation <id>] [--limit <n>] [--failures-only]
           one line for each turn, newest first
  show     <turn-id> [--step <n>] [--with-content] [--html <file> [--force]] [--failures-only]
           the trace of one turn; --html writes one structural HTML file
  replay   <turn-id> | --conversation <id> | --all [--failures-only]
           runs the current projection and policy code over stored rows
  cluster  <path>... [--failures-only]
           groups failures across database files and directories of .db files
  diff     <A> <B> [--db-b <path>] [--failures-only]
           compares turn:<id> with turn:<id>, or cohort:<field>=<value> with
           cohort:<field>=<value>; field is config_hash, model_id, profile_name
           or privacy_mode
  fork     <turn-id> --from-step <n> --endpoint <url> [--model <id>] [--profile <name>]
           [--wire native|json_fallback] [--system-prompt <file>] [--tool-desc <file>]
           [--mock-results <file>] [--api-key-env <NAME>] [--allow-remote]
           [--scratch <dir>] [--with-content] [--html <file> [--force]] [--failures-only]
           runs the turn again on the real engine from model step n with one change:
           the steps before n replay from the record, then the model answers; a call
           with no recorded result ends the fork with stub_miss. The turn writes to a
           scratch database, never to --db. A turn in mode local_standard or
           local_strict forks only to http://127.0.0.1 or http://[::1]; a hosted_strict
           turn forks to a remote endpoint only with --allow-remote. --api-key-env names
           the environment variable that holds the credential; no flag takes the
           credential itself, and no output prints it or the endpoint.
           --failures-only keeps the compared steps that differ or carry a signal.
  promote  <turn-id> --out <file.yaml> [--force]
           writes a structural scenario seed with a TODO for each user message and
           each tool result
  export-otel <turn-id> --out <file.json> [--force]
           writes the turn as one trace in the OpenTelemetry OTLP JSON file form;
           promote and export-otel take --failures-only and write the whole turn

flags of every command:
  --db <path>   the database file (cluster takes paths instead); the default is
                $INSPECT_DB. The app keeps it at
                ~/Library/Containers/org.accesslayer.desktop/Data/Library/Application Support/AccessLayer/state.db
  --json        one JSON object
  --brief       a short form of at most 2048 bytes (4096 for list and cluster);
                it does not take --with-content
  --json --brief  the short form as one compact JSON object under the same cap

output holds structural data only; --with-content adds what the model received
or wrote, except the result of a tool that can return web page text. A file that
inspect writes holds structural data only. It replaces an existing file only with
--force, and never a database that the command reads or that database's -wal,
-shm or lock file.

inspect opens a database read-only and takes no app lock, but SQLite can create
the -wal and -shm files next to it: run inspect as the user who owns the database.

exit codes: 0 the command ran (also a fork that ended at a stub miss), 1 usage or
runtime error, 2 replay found a difference, 3 a privacy tripwire refused to write a
file.
`

const (
	exitOK       = 0
	exitError    = 1
	exitDiffer   = 2
	exitTripwire = 3
)

// Codes of the JSON error object.
const (
	errUsage      = "usage"
	errNotFound   = "not_found"
	errOpen       = "open_failed"
	errRead       = "read_failed"
	errWrite      = "write_failed"
	errTripwire   = "privacy_tripwire"
	errNotRegular = "not_a_regular_file"
	errExists     = "file_exists"
	errProtected  = "protected_path"
	errSidecar    = "sidecar_not_writable"
)

func main() {
	// An interrupt cancels the command, so a fork returns through its defers and removes
	// its temporary scratch database.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.Getenv)
	stop()
	os.Exit(code)
}

// run is the whole command: it parses args, writes the output to stdout and notes to
// stderr, and returns the exit code.
func run(ctx context.Context, args []string, stdout, stderr io.Writer, getenv func(string) string) int {
	if len(args) == 0 {
		_, _ = io.WriteString(stderr, usage)
		return exitError
	}
	switch args[0] {
	case "help", "-h", "-help", "--help":
		_, _ = io.WriteString(stdout, usage)
		return exitOK
	}
	c := &command{ctx: ctx, name: args[0], stdout: stdout, stderr: stderr, getenv: getenv, json: wantsJSON(args[1:])}
	switch c.name {
	case "list":
		return c.list(args[1:])
	case "show":
		return c.show(args[1:])
	case "replay":
		return c.replay(args[1:])
	case "cluster":
		return c.cluster(args[1:])
	case "diff":
		return c.diff(args[1:])
	case "fork":
		return c.fork(args[1:])
	case "promote":
		return c.promote(args[1:])
	case "export-otel":
		return c.exportOTel(args[1:])
	}
	c.name = "inspect"
	return c.fail(exitError, errUsage, fmt.Sprintf("unknown command %q; run inspect help", args[0]))
}

// wantsJSON reports whether args ask for JSON, so that an error before the flags parse is
// still a JSON object.
func wantsJSON(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		switch a {
		case "-json", "--json", "-json=true", "--json=true":
			return true
		}
	}
	return false
}

type command struct {
	// ctx ends when the process gets an interrupt.
	ctx    context.Context
	name   string
	stdout io.Writer
	stderr io.Writer
	getenv func(string) string
	json   bool
	// dbs are the databases the command opened; no file it writes may replace one of them.
	dbs []string
}

type errorObject struct {
	SchemaVersion int    `json:"schema_version"`
	Kind          string `json:"kind"`
	Code          string `json:"code"`
	Message       string `json:"message"`
}

func (c *command) fail(exit int, code, message string) int {
	if c.json {
		_ = report.WriteJSON(c.stdout, errorObject{SchemaVersion: report.SchemaVersion, Kind: "error", Code: code, Message: message})
	} else {
		fmt.Fprintf(c.stderr, "%s: %s\n", c.name, message)
	}
	return exit
}

// errBriefContent is the usage error of --with-content with --brief.
const errBriefContent = "--brief holds structural data only, so it does not take --with-content"

func (c *command) usageError(format string, args ...any) int {
	return c.fail(exitError, errUsage, fmt.Sprintf(format, args...)+"; run inspect help")
}

func (c *command) warn(note string) {
	fmt.Fprintf(c.stderr, "%s: warning: %s\n", c.name, note)
}

type options struct {
	db           string
	json         bool
	brief        bool
	failuresOnly bool
}

func (c *command) flags(withDB bool) (*flag.FlagSet, *options) {
	fs := flag.NewFlagSet(c.name, flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	o := &options{}
	if withDB {
		fs.StringVar(&o.db, "db", "", "")
	}
	fs.BoolVar(&o.json, "json", false, "")
	fs.BoolVar(&o.brief, "brief", false, "")
	fs.BoolVar(&o.failuresOnly, "failures-only", false, "")
	return fs, o
}

// parse parses flags that may come before, between and after the positional arguments, and
// returns the positional arguments. Everything after "--" is positional.
func parse(fs *flag.FlagSet, args []string) ([]string, error) {
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, err
		}
		rest := fs.Args()
		if len(rest) == 0 {
			return pos, nil
		}
		if n := len(args) - len(rest); n > 0 && args[n-1] == "--" {
			return append(pos, rest...), nil
		}
		pos, args = append(pos, rest[0]), rest[1:]
	}
}

func visited(fs *flag.FlagSet, name string) bool {
	seen := false
	fs.Visit(func(f *flag.Flag) { seen = seen || f.Name == name })
	return seen
}

func (c *command) parse(fs *flag.FlagSet, o *options, args []string) ([]string, int) {
	pos, err := parse(fs, args)
	if err != nil {
		return nil, c.usageError("%v", err)
	}
	return pos, exitOK
}

// pathFree is the message of err without the file path that an os error names, so that no
// home path reaches the output.
func pathFree(err error, path string) string { return pathFreeAs(err, path, "the database path") }

// pathFreeAs is pathFree with label in place of the path.
func pathFreeAs(err error, path, label string) string {
	msg := err.Error()
	var pe *fs.PathError
	if errors.As(err, &pe) {
		msg = pe.Op + ": " + pe.Err.Error()
	}
	if path == "" {
		return msg
	}
	if abs, err := filepath.Abs(path); err == nil {
		msg = strings.ReplaceAll(msg, abs, label)
	}
	return strings.ReplaceAll(msg, path, label)
}

// open opens the database of --db or INSPECT_DB read-only.
func (c *command) open(ctx context.Context, path string) (*ostore.Reader, int) {
	if path == "" {
		path = c.getenv("INSPECT_DB")
	}
	if path == "" {
		return nil, c.usageError("no database: pass --db <path> or set INSPECT_DB")
	}
	r, err := ostore.Open(ctx, path)
	switch {
	case errors.Is(err, ostore.ErrSidecar):
		return nil, c.fail(exitError, errSidecar, err.Error())
	case err != nil:
		return nil, c.fail(exitError, errOpen, "the database does not open: "+pathFree(err, path))
	}
	c.dbs = append(c.dbs, path)
	if r.Newer() {
		c.warn(fmt.Sprintf("the database has migration %d, newer than the %d that this build knows; it may hold rows this build does not read", r.Migration(), lastKnown()))
	}
	return r, exitOK
}

func lastKnown() int { return ostore.LatestMigration() }

func (c *command) readError(err error) int {
	if errors.Is(err, ostore.ErrNotFound) {
		return c.fail(exitError, errNotFound, err.Error())
	}
	return c.fail(exitError, errRead, "read failed: "+err.Error())
}

// emit writes v in the format the options ask for.
func (c *command) emit(o *options, v any, text func(io.Writer) error, brief func() string, briefJSON func() ([]byte, error)) int {
	var err error
	switch {
	case o.json && o.brief:
		var b []byte
		if b, err = briefJSON(); err == nil {
			_, err = c.stdout.Write(b)
		}
	case o.json:
		err = report.WriteJSON(c.stdout, v)
	case o.brief:
		_, err = io.WriteString(c.stdout, brief())
	default:
		err = text(c.stdout)
	}
	if err != nil {
		return c.fail(exitError, errWrite, "write failed: "+err.Error())
	}
	return exitOK
}

func (c *command) list(args []string) int {
	fs, o := c.flags(true)
	conv := fs.String("conversation", "", "")
	limit := fs.Int("limit", report.DefaultLimit, "")
	pos, code := c.parse(fs, o, args)
	switch {
	case code != exitOK:
		return code
	case len(pos) > 0:
		return c.usageError("list takes no arguments")
	case *limit <= 0:
		return c.usageError("--limit must be a positive number")
	}
	ctx := c.ctx
	r, code := c.open(ctx, o.db)
	if code != exitOK {
		return code
	}
	defer r.Close()
	l, err := report.BuildList(ctx, r, report.ListOptions{ConversationID: *conv, Limit: *limit, FailuresOnly: o.failuresOnly})
	if err != nil {
		return c.readError(err)
	}
	return c.emit(o, l, func(w io.Writer) error { return report.ListText(w, l) }, func() string { return report.ListBrief(l) }, func() ([]byte, error) { return report.ListBriefJSON(l) })
}

// written confirms a file that a command wrote.
type written struct {
	SchemaVersion int    `json:"schema_version"`
	Kind          string `json:"kind"`
	TurnID        string `json:"turn_id"`
	Bytes         int    `json:"bytes"`
}

// writeError maps the error of a file write to its exit code and error object. It names no
// path.
func (c *command) writeError(err error, path string) int {
	var trip *tripwire.Error
	switch {
	case err == nil:
		return exitOK
	case errors.As(err, &trip):
		return c.fail(exitTripwire, errTripwire, trip.Error())
	case errors.Is(err, tripwire.ErrProtected):
		return c.fail(exitError, errProtected, err.Error())
	case errors.Is(err, tripwire.ErrNotRegular):
		return c.fail(exitError, errNotRegular, err.Error())
	case errors.Is(err, tripwire.ErrExists):
		return c.fail(exitError, errExists, err.Error())
	}
	return c.fail(exitError, errWrite, "write failed: "+pathFreeAs(err, path, "the output path"))
}

// confirm prints that a file was written: one line, or one JSON object whose kind ends in
// _brief for the brief form.
func (c *command) confirm(o *options, kind, what, turnID string, n int) int {
	w := written{SchemaVersion: report.SchemaVersion, Kind: kind, TurnID: turnID, Bytes: n}
	return c.emit(o, w, func(out io.Writer) error {
		_, err := fmt.Fprintf(out, "wrote %s of turn %s, %d bytes\n", what, turnID, n)
		return err
	}, func() string {
		return fmt.Sprintf("%s turn=%s bytes=%d\n", kind, turnID, n)
	}, func() ([]byte, error) {
		b := w
		b.Kind += "_brief"
		var buf bytes.Buffer
		err := report.WriteJSON(&buf, b)
		return buf.Bytes(), err
	})
}

func (c *command) show(args []string) int {
	fs, o := c.flags(true)
	step := fs.Int("step", 0, "")
	withContent := fs.Bool("with-content", false, "")
	htmlPath := fs.String("html", "", "")
	force := fs.Bool("force", false, "")
	pos, code := c.parse(fs, o, args)
	switch {
	case code != exitOK:
		return code
	case len(pos) != 1:
		return c.usageError("show takes one turn ID")
	case *withContent && o.brief:
		return c.usageError(errBriefContent)
	case *htmlPath != "" && *withContent:
		return c.usageError("--html writes structural data only, so it does not take --with-content")
	case *htmlPath != "" && (o.brief || visited(fs, "step")):
		return c.usageError("--html does not combine with --brief or --step")
	case *force && *htmlPath == "":
		return c.usageError("--force goes with --html")
	}
	ctx := c.ctx
	r, code := c.open(ctx, o.db)
	if code != exitOK {
		return code
	}
	defer r.Close()
	content := turntrace.Structural
	if *withContent {
		content = turntrace.StepContent
	}
	t, err := report.LoadTrace(ctx, r, pos[0], content)
	if err != nil {
		return c.readError(fmt.Errorf("turn %s: %w", pos[0], err))
	}
	if o.failuresOnly {
		t = report.FailuresOnly(t)
	}
	if *htmlPath != "" {
		n, err := ohtml.Write(*htmlPath, t, tripwire.Options{Force: *force, Databases: c.dbs})
		if code := c.writeError(err, *htmlPath); code != exitOK {
			return code
		}
		return c.confirm(o, "html_written", "the trace as HTML", t.Turn.ID, n)
	}
	if visited(fs, "step") {
		d, ok := report.NewStepDetail(t, *step)
		if !ok {
			return c.fail(exitError, errNotFound, "turn "+t.Turn.ID+" has no step "+strconv.Itoa(*step)+"; its steps are: "+report.StepNumbers(t))
		}
		return c.emit(o, d, func(w io.Writer) error { return report.StepText(w, d) }, func() string { return report.StepBrief(d) }, func() ([]byte, error) { return report.StepBriefJSON(d) })
	}
	return c.emit(o, t, func(w io.Writer) error { return report.ShowText(w, t) }, func() string { return report.ShowBrief(t) }, func() ([]byte, error) { return report.ShowBriefJSON(t) })
}

func (c *command) replay(args []string) int {
	fs, o := c.flags(true)
	conv := fs.String("conversation", "", "")
	all := fs.Bool("all", false, "")
	pos, code := c.parse(fs, o, args)
	if code != exitOK {
		return code
	}
	targets := len(pos)
	if *conv != "" {
		targets++
	}
	if *all {
		targets++
	}
	if targets != 1 || len(pos) > 1 {
		return c.usageError("replay takes one of <turn-id>, --conversation <id> or --all")
	}
	ctx := c.ctx
	r, code := c.open(ctx, o.db)
	if code != exitOK {
		return code
	}
	defer r.Close()
	var rep replay.Report
	var err error
	switch {
	case len(pos) == 1:
		if rep, err = replay.OneTurn(ctx, r, pos[0]); err != nil {
			err = fmt.Errorf("turn %s: %w", pos[0], err)
		}
	case *conv != "":
		if rep, err = replay.Conversation(ctx, r, *conv); err != nil {
			err = fmt.Errorf("conversation %s: %w", *conv, err)
		}
	default:
		rep, err = replay.All(ctx, r)
	}
	if err != nil {
		return c.readError(err)
	}
	out := rep
	if o.failuresOnly {
		out = report.ReplayFailuresOnly(rep)
	}
	if code := c.emit(o, out, func(w io.Writer) error { return report.ReplayText(w, out) }, func() string { return report.ReplayBrief(out) }, func() ([]byte, error) { return report.ReplayBriefJSON(out) }); code != exitOK {
		return code
	}
	if rep.Differ() {
		return exitDiffer
	}
	return exitOK
}

func (c *command) cluster(args []string) int {
	fs, o := c.flags(false)
	pos, code := c.parse(fs, o, args)
	if code != exitOK {
		return code
	}
	if len(pos) == 0 {
		return c.usageError("cluster takes one or more database files or directories")
	}
	cl := report.ClusterPaths(c.ctx, pos, o.failuresOnly, c.warn)
	return c.emit(o, cl, func(w io.Writer) error { return report.ClusterText(w, cl) }, func() string { return report.ClusterBrief(cl) }, func() ([]byte, error) { return report.ClusterBriefJSON(cl) })
}

func (c *command) diff(args []string) int {
	fs, o := c.flags(true)
	dbB := fs.String("db-b", "", "")
	pos, code := c.parse(fs, o, args)
	if code != exitOK {
		return code
	}
	if len(pos) != 2 {
		return c.usageError("diff takes two targets")
	}
	ta, errA := report.ParseTarget(pos[0])
	tb, errB := report.ParseTarget(pos[1])
	switch {
	case errA != nil || errB != nil:
		return c.usageError("%v", report.ErrTarget)
	case ta.IsTurn() != tb.IsTurn():
		return c.usageError("diff compares two targets of the same kind")
	}
	ctx := c.ctx
	ra, code := c.open(ctx, o.db)
	if code != exitOK {
		return code
	}
	defer ra.Close()
	rb := ra
	if *dbB != "" {
		if rb, code = c.open(ctx, *dbB); code != exitOK {
			return code
		}
		defer rb.Close()
	}
	if ta.IsTurn() {
		a, err := report.LoadTrace(ctx, ra, ta.TurnID, turntrace.Structural)
		if err != nil {
			return c.readError(fmt.Errorf("%s: %w", ta, err))
		}
		b, err := report.LoadTrace(ctx, rb, tb.TurnID, turntrace.Structural)
		if err != nil {
			return c.readError(fmt.Errorf("%s: %w", tb, err))
		}
		d := report.BuildTurnDiff(a, b, o.failuresOnly)
		return c.emit(o, d, func(w io.Writer) error { return report.TurnDiffText(w, d) }, func() string { return report.TurnDiffBrief(d) }, func() ([]byte, error) { return report.TurnDiffBriefJSON(d) })
	}
	sa, _, err := report.LoadSamples(ctx, ra, 0)
	if err != nil {
		return c.readError(err)
	}
	sb := sa
	if rb != ra {
		if sb, _, err = report.LoadSamples(ctx, rb, 1); err != nil {
			return c.readError(err)
		}
	}
	if o.failuresOnly {
		sa, sb = report.SignalSamples(sa), report.SignalSamples(sb)
	}
	ca, cb := report.SelectCohort(sa, ta.Field, ta.Value), report.SelectCohort(sb, tb.Field, tb.Value)
	for _, side := range []struct {
		name string
		t    report.Target
		n    int
	}{{"A", ta, len(ca)}, {"B", tb, len(cb)}} {
		if side.n == 0 {
			return c.fail(exitError, errNotFound, fmt.Sprintf("side %s, %s, matches no turn", side.name, side.t))
		}
	}
	d := report.BuildCohortDiff(ta, tb, ca, cb)
	return c.emit(o, d, func(w io.Writer) error { return report.CohortDiffText(w, d) }, func() string { return report.CohortDiffBrief(d) }, func() ([]byte, error) { return report.CohortDiffBriefJSON(d) })
}
