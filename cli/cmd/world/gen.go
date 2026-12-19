package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/argus-labs/world-engine/world/gen"
	"github.com/argus-labs/world-engine/world/msgpack"
)

type genOptions struct {
	pkg           string
	dir           string
	binary        string
	from          string
	schemaPath    string
	tsOut         string
	csOut         string
	csNamespace   string
	csClass       string
	breaking      bool
	check         bool
	recordRelease bool
}

func runGen(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	var opts genOptions

	fs := flag.NewFlagSet("world gen", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.StringVar(&opts.pkg, "pkg", ".", "Go main package to inspect via --dump-schema")
	fs.StringVar(&opts.dir, "dir", "", "working directory for go run")
	fs.StringVar(&opts.binary, "binary", "", "pre-built shard binary to run with --dump-schema")
	fs.StringVar(&opts.from, "from", "", "load schema from HTTP URL (http://.../schema) or schema.json file")
	fs.StringVar(&opts.schemaPath, "schema", "", "checked-in schema.json path for append-only lineage")
	fs.StringVar(&opts.tsOut, "ts", "", "output path for generated TypeScript bindings (game.gen.ts)")
	fs.StringVar(&opts.csOut, "cs", "", "output path for generated C# bindings (Game.g.cs)")
	fs.StringVar(&opts.csNamespace, "cs-namespace", "WorldGame", "C# namespace for generated bindings")
	fs.StringVar(&opts.csClass, "cs-class", "Game", "C# class prefix for generated bindings")
	fs.BoolVar(&opts.breaking, "breaking", false, "allow breaking schema changes (resets acceptedHashes)")
	fs.BoolVar(&opts.check, "check", false, "fail if schema.json or generated outputs are out of date")
	fs.BoolVar(
		&opts.recordRelease,
		"record-release",
		false,
		"pin current schemaHash in releasedHashes so dev saves never evict it",
	)

	if err := fs.Parse(args); err != nil {
		return errUsage
	}

	if fs.NArg() > 0 {
		fmt.Fprintf(
			stderr,
			"world gen: unexpected positional arguments %v (use --pkg <path> before flags)\n",
			fs.Args(),
		)

		return errUsage
	}

	return executeGen(ctx, opts, stdout)
}

func executeGen(ctx context.Context, opts genOptions, stdout io.Writer) error {
	schema, err := loadSchemaSource(ctx, opts)
	if err != nil {
		return err
	}

	if opts.schemaPath != "" {
		merged, changed, syncErr := gen.SyncSchemaWithOptions(opts.schemaPath, schema, gen.SyncSchemaOptions{
			Breaking:      opts.breaking,
			CheckOnly:     opts.check,
			RecordRelease: opts.recordRelease,
		})
		if syncErr != nil {
			return syncErr
		}

		schema = merged
		if changed {
			fmt.Fprintf(stdout, "updated %s (rev %d, hash %s)\n",
				opts.schemaPath, schema.SchemaRevision, shortHash(schema.SchemaHash))
		}
	}

	if opts.tsOut != "" {
		if err := emitTS(schema, opts.tsOut, opts.check, stdout); err != nil {
			return err
		}
	}

	if opts.csOut != "" {
		csOpts := gen.CSharpOptions{Namespace: opts.csNamespace, ClassName: opts.csClass}
		if err := emitCS(schema, opts.csOut, csOpts, opts.check, stdout); err != nil {
			return err
		}
	}

	if opts.check {
		fmt.Fprintf(stdout, "ok (rev %d, hash %s)\n", schema.SchemaRevision, shortHash(schema.SchemaHash))
	}

	return nil
}

func loadSchemaSource(ctx context.Context, opts genOptions) (*msgpack.Schema, error) {
	switch {
	case opts.from != "":
		if strings.HasPrefix(opts.from, "http://") || strings.HasPrefix(opts.from, "https://") {
			return gen.LoadFromURL(ctx, opts.from)
		}

		return gen.LoadFromFile(opts.from)
	case opts.binary != "":
		return gen.LoadFromBinary(ctx, opts.binary)
	default:
		return gen.LoadFromPackage(ctx, opts.dir, opts.pkg)
	}
}

func emitTS(schema *msgpack.Schema, outPath string, check bool, stdout io.Writer) error {
	raw, err := gen.GenerateTypeScript(schema)
	if err != nil {
		return err
	}

	changed, err := gen.WriteIfChanged(outPath, raw, check)
	if err != nil {
		return err
	}

	if changed {
		fmt.Fprintf(stdout, "generated %s\n", outPath)
	}

	return nil
}

func emitCS(schema *msgpack.Schema, outPath string, opts gen.CSharpOptions, check bool, stdout io.Writer) error {
	raw, err := gen.GenerateCSharp(schema, opts)
	if err != nil {
		return err
	}

	changed, err := gen.WriteIfChanged(outPath, raw, check)
	if err != nil {
		return err
	}

	if changed {
		fmt.Fprintf(stdout, "generated %s\n", outPath)
	}

	return nil
}

func shortHash(h string) string {
	if len(h) > 12 {
		return h[:12]
	}

	return h
}
