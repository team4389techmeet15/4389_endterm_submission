package main

import (
	"context"
	"fmt"

	"accesslayer/internal/observe/otel"
	"accesslayer/internal/observe/promote"
	ostore "accesslayer/internal/observe/store"
	"accesslayer/internal/observe/tripwire"
)

func (c *command) promote(args []string) int {
	return c.export(args, "a scenario seed", "promote", func(ctx context.Context, r *ostore.Reader, turnID string) ([]byte, error) {
		return promote.Seed(ctx, r, turnID)
	})
}

func (c *command) exportOTel(args []string) int {
	return c.export(args, "an OpenTelemetry trace", "export_otel", otel.File)
}

// export writes the file that build returns for one turn to --out, under the rules of
// tripwire.Write. Each line of the file holds one value, so the tripwire reads each line as
// one unit. --failures-only changes nothing: the file holds the whole turn.
func (c *command) export(args []string, what, kind string, build func(context.Context, *ostore.Reader, string) ([]byte, error)) int {
	fs, o := c.flags(true)
	out := fs.String("out", "", "")
	force := fs.Bool("force", false, "")
	pos, code := c.parse(fs, o, args)
	switch {
	case code != exitOK:
		return code
	case len(pos) != 1:
		return c.usageError("%s takes one turn ID", c.name)
	case *out == "":
		return c.usageError("%s needs --out <file>", c.name)
	}
	ctx := c.ctx
	r, code := c.open(ctx, o.db)
	if code != exitOK {
		return code
	}
	defer r.Close()
	data, err := build(ctx, r, pos[0])
	if err != nil {
		return c.readError(fmt.Errorf("turn %s: %w", pos[0], err))
	}
	if code := c.writeError(tripwire.Write(*out, data, tripwire.Lines(string(data)), tripwire.Options{Force: *force, Databases: c.dbs}), *out); code != exitOK {
		return code
	}
	return c.confirm(o, kind, what, pos[0], len(data))
}
