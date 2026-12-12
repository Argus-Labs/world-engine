// Package gen implements `world gen`: it derives a shard's wire schema from its Go packages,
// brings cardinal.lock up to date, and writes the Go codecs and the .proto file.
package gen

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire/wiregen"

	"github.com/argus-labs/world-engine/cli/internal/printer"
)

// ErrDrift is returned by `world gen --check` when a generated file is missing or out of date.
var ErrDrift = errors.New("generated files are out of date; run `world gen` and commit the result")

// Cmd is the `world gen` command.
type Cmd struct {
	Packages      []string `arg:"" optional:"" help:"Go packages that declare the shard's modules, as 'go list' takes them (default: the current directory). One cardinal.lock pins them all."`
	Check         bool     `                   help:"Write nothing; exit non-zero if cardinal.lock, the Go codecs or the .proto file are missing or out of date"`
	Lock          string   `                   help:"Path of cardinal.lock (default: in the first package's directory)"                                                                               type:"path"`
	ProtoPackage  string   `                   help:"Protobuf package of the .proto file (default: the first package's Go name)"`
	Proto         string   `                   help:"Path of the .proto file (default: <proto-package>.proto next to cardinal.lock)"                                                                  type:"path"`
	Rename        []string `                   help:"Note that a type or field was renamed, so it keeps its number: combat.Health.HP=Current, combat.Health=combat.Vitals"                                        placeholder:"FROM=TO"`
	AllowBreaking bool     `                   help:"Accept a breaking change. One to a type clients receive also raises the protocol epoch; one to a private type does not"`
	Released      []string `                   help:"Refuse a lock not descended from the one in this git revision (a release tag, origin/main); REV:PATH for another path"                                       placeholder:"REV[:PATH]"`
	CSharp        string   `                   help:"Also write the C# client code: to this file if it ends in .cs, otherwise into this directory as <ProtoPackage>.g.cs. --check then covers it too" type:"path" placeholder:"PATH"       name:"csharp"`
	CSharpNS      string   `                   help:"C# namespace of the client code (default: Shard.<ProtoPackage>)"                                                                                             placeholder:"NAMESPACE"  name:"csharp-namespace"`
	Dir           string   `                   help:"The directory the packages are resolved from (default: the current one)"                                                                         type:"path" placeholder:"DIR"                                short:"C"`
}

// Run generates the files, or with --check reports whether they are current.
func (c *Cmd) Run() error {
	renames, err := parseRenames(c.Rename)
	if err != nil {
		return err
	}

	result, err := wiregen.Generate(wiregen.Options{
		Dir:           c.Dir,
		Patterns:      c.Packages,
		LockPath:      c.Lock,
		ProtoPackage:  c.ProtoPackage,
		ProtoPath:     c.Proto,
		Renames:       renames,
		AllowBreaking: c.AllowBreaking && !c.Check,
	})
	if errors.Is(err, wiregen.ErrBreaking) && result != nil {
		for _, f := range result.Findings {
			printer.Infoln(f.String())
		}

		if c.Check {
			return eris.Wrap(ErrDrift, err.Error())
		}

		return eris.Wrap(err, "pass --rename FROM=TO for a rename, or --allow-breaking to accept the change")
	}

	if err != nil {
		return eris.Wrap(err, "world gen")
	}

	if err := c.addCSharp(result); err != nil {
		return err
	}

	for line := range strings.SplitSeq(strings.TrimSpace(result.Summary()), "\n") {
		printer.Infoln(line)
	}

	if err := c.checkReleased(result); err != nil {
		return err
	}

	stale := result.Stale()

	if c.Check {
		if len(stale) == 0 {
			printer.Successf("%d generated files are up to date\n", len(result.Files))
			return nil
		}

		for _, path := range stale {
			printer.Errorf("out of date: %s\n", path)
		}

		return ErrDrift
	}

	if err := result.Write(); err != nil {
		return eris.Wrap(err, "write generated files")
	}

	for _, path := range stale {
		printer.Infof("wrote %s\n", path)
	}

	printer.Successf("%d generated files are up to date\n", len(result.Files))

	return nil
}

// checkReleased requires the lock to descend from each released lock. A revision with no lock at
// the path is reported and skipped: nothing was released there.
func (c *Cmd) checkReleased(result *wiregen.Result) error {
	for _, spec := range c.Released {
		released, where, err := wiregen.ReleasedLock(context.Background(), c.Dir, result.LockPath, spec)
		if err != nil {
			return eris.Wrapf(err, "--released %s", spec)
		}

		if released == nil {
			printer.Notificationf("! %s does not exist: nothing released there to check the lineage against\n", where)
			continue
		}

		if err := result.Lock.CheckLineage(released); err != nil {
			return eris.Wrapf(err, "--released %s", where)
		}

		printer.Infof("descends from %s (revision %s)\n", where, released.Revision())
	}

	return nil
}

// addCSharp adds the C# client code to the files of the run when --csharp asks for it, so that
// --check and the write below treat it as they treat the other generated files.
func (c *Cmd) addCSharp(result *wiregen.Result) error {
	if c.CSharp == "" {
		return nil
	}

	err := result.AddCSharp(wiregen.CSharpOptions{Path: c.CSharp, ProtoPackage: c.ProtoPackage, Namespace: c.CSharpNS})
	if err != nil {
		return eris.Wrap(err, "world gen")
	}

	if c.Check {
		return nil
	}

	// The C# file usually goes into another tree, whose directory may not be there yet.
	dir := filepath.Dir(result.Files[len(result.Files)-1].Path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return eris.Wrap(err, "create the C# output directory")
	}

	return nil
}

// parseRenames reads rename notes written as FROM=TO.
func parseRenames(notes []string) ([]wire.Rename, error) {
	renames := make([]wire.Rename, 0, len(notes))

	for _, note := range notes {
		from, to, ok := strings.Cut(note, "=")
		if !ok || from == "" || to == "" {
			return nil, eris.Errorf("--rename %q: want FROM=TO, such as combat.Health.HP=Current", note)
		}

		renames = append(renames, wire.Rename{From: strings.TrimSpace(from), To: strings.TrimSpace(to)})
	}

	return renames, nil
}
