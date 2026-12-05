package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"

	"accesslayer/internal/observe/fork"
	ohtml "accesslayer/internal/observe/html"
	"accesslayer/internal/observe/report"
	"accesslayer/internal/observe/tripwire"
)

// envName is the form of an environment variable name. A value of another form may be a
// credential typed in place of the name, so no message repeats it.
var envName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,127}$`)

// overrideFlags are the flags that change a fork, in the order its report names them.
var overrideFlags = []string{"model", "profile", "wire", "system-prompt", "tool-desc", "mock-results"}

func (c *command) fork(args []string) int {
	fs, o := c.flags(true)
	from := fs.Int("from-step", 0, "")
	endpoint := fs.String("endpoint", "", "")
	modelID := fs.String("model", "", "")
	profile := fs.String("profile", "", "")
	wire := fs.String("wire", "", "")
	promptFile := fs.String("system-prompt", "", "")
	toolFile := fs.String("tool-desc", "", "")
	mockFile := fs.String("mock-results", "", "")
	keyEnv := fs.String("api-key-env", "", "")
	allowRemote := fs.Bool("allow-remote", false, "")
	scratch := fs.String("scratch", "", "")
	withContent := fs.Bool("with-content", false, "")
	htmlPath := fs.String("html", "", "")
	force := fs.Bool("force", false, "")
	pos, code := c.parse(fs, o, args)
	switch {
	case code != exitOK:
		return code
	case len(pos) != 1:
		return c.usageError("fork takes one turn ID")
	case !visited(fs, "from-step"):
		return c.usageError("fork needs --from-step <n>, the number of a model step of the turn")
	case *endpoint == "":
		return c.usageError("fork needs --endpoint <url>: the connection of the source turn is not recorded")
	case *withContent && o.brief:
		return c.usageError(errBriefContent)
	case *htmlPath != "" && *withContent:
		return c.usageError("--html writes structural data only, so it does not take --with-content")
	case *force && *htmlPath == "":
		return c.usageError("--force goes with --html")
	}
	opts := fork.Options{TurnID: pos[0], FromStep: *from, Endpoint: *endpoint, ModelID: *modelID, Profile: *profile, Wire: *wire,
		AllowRemote: *allowRemote, ScratchDir: *scratch, WithContent: *withContent, FailuresOnly: o.failuresOnly, Overrides: []string{}}
	for _, name := range overrideFlags {
		if visited(fs, name) {
			opts.Overrides = append(opts.Overrides, "--"+name)
		}
	}
	if visited(fs, "api-key-env") {
		if !envName.MatchString(*keyEnv) {
			return c.usageError("--api-key-env takes the name of an environment variable, never a credential")
		}
		v := c.getenv(*keyEnv)
		if v == "" {
			return c.usageError("the environment variable that --api-key-env names is not set")
		}
		opts.Credential = []byte(v)
	}
	if *promptFile != "" {
		b, code := c.readInput(*promptFile, "--system-prompt")
		if code != exitOK {
			return code
		}
		if len(b) == 0 {
			return c.usageError("the --system-prompt file is empty")
		}
		prompt := string(b)
		opts.SystemPrompt = &prompt
	}
	if *toolFile != "" {
		b, code := c.readInput(*toolFile, "--tool-desc")
		if code != exitOK {
			return code
		}
		var err error
		if opts.Tools, err = fork.ParseToolDesc(b); err != nil {
			return c.forkError(pos[0], err)
		}
	}
	if *mockFile != "" {
		b, code := c.readInput(*mockFile, "--mock-results")
		if code != exitOK {
			return code
		}
		var err error
		if opts.Mocks, err = fork.ParseMockResults(b); err != nil {
			return c.forkError(pos[0], err)
		}
	}
	ctx := c.ctx
	r, code := c.open(ctx, o.db)
	if code != exitOK {
		return code
	}
	defer r.Close()
	if *htmlPath != "" {
		if code := c.writeError(tripwire.Target(*htmlPath, tripwire.Options{Force: *force, Databases: c.dbs}), *htmlPath); code != exitOK {
			return code
		}
	}
	res, err := fork.Run(ctx, r, opts)
	if err != nil {
		return c.forkError(pos[0], err)
	}
	if res.ScratchDB != "" {
		c.dbs = append(c.dbs, res.ScratchDB)
	}
	if *htmlPath != "" {
		_, err := ohtml.Write(*htmlPath, res.Trace, tripwire.Options{Force: *force, Databases: c.dbs})
		if code := c.writeError(err, *htmlPath); code != exitOK {
			return code
		}
	}
	f := res.Report
	return c.emit(o, f, func(w io.Writer) error { return report.ForkText(w, f) }, func() string { return report.ForkBrief(f) }, func() ([]byte, error) { return report.ForkBriefJSON(f) })
}

// readInput reads one input file of a flag. Its error names the flag, not the path.
func (c *command) readInput(path, flag string) ([]byte, int) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, c.fail(exitError, errRead, "the "+flag+" file does not read: "+pathFreeAs(err, path, "the file"))
	}
	return b, exitOK
}

func (c *command) forkError(turnID string, err error) int {
	var fe *fork.Error
	switch {
	case c.ctx.Err() != nil:
		return c.fail(exitError, fork.CodeInterrupted, "the fork was interrupted")
	case errors.As(err, &fe) && fe.Code == fork.CodeUsage:
		return c.usageError("%s", fe.Message)
	case errors.As(err, &fe):
		return c.fail(exitError, fe.Code, fe.Message)
	}
	return c.readError(fmt.Errorf("turn %s: %w", turnID, err))
}
