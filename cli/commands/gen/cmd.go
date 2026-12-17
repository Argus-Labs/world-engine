// Package gen implements `world gen`: it derives a shard's wire schema from its Go packages,
// brings world.lock up to date, and writes the Go codecs and the .proto file.
package gen

import (
	"context"
	"encoding/json"
	"fmt"
	"os"

	"github.com/argus-labs/world-engine/cli/internal/generate"
	"github.com/argus-labs/world-engine/cli/internal/printer"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

// Cmd is the `world gen` command.
type Cmd struct {
	JSON          bool     `name:"json"             help:"Print the generation report as JSON"`
	Packages      []string `                        help:"Packages sharing one lock. Defaults to each shard tree in world.toml, or . outside a project."                                                   arg:"" optional:""`
	Check         bool     `                        help:"Write nothing; exit non-zero if any generated files (including configured clients) are missing or out of date"`
	Lock          string   `                        help:"Path of world.lock (default: in the first package's directory)"                                                                                                     type:"path"`
	ProtoPackage  string   `                        help:"Protobuf package of the .proto file (default: the first package's Go name)"`
	Proto         string   `                        help:"Path of the .proto file (default: <proto-package>.proto next to world.lock)"                                                                                        type:"path"`
	Rename        []string `                        help:"Note that a type or field was renamed, so it keeps its number: combat.Health.HP=Current, combat.Health=combat.Vitals"                                                           placeholder:"FROM=TO"`
	AllowBreaking bool     `                        help:"Accept a breaking change. One to a type clients receive also raises the protocol epoch; one to a private type does not"`
	Released      []string `                        help:"Refuse a lock not descended from the one in this git revision (a release tag, origin/main); REV:PATH for another path"                                                          placeholder:"REV[:PATH]"`
	TypeScript    string   `name:"typescript"       help:"Write a typed browser client for each schema into this directory. --check covers it too"                                                                            type:"path" placeholder:"DIR"`
	CSharp        string   `name:"csharp"           help:"Also write the C# client code: to this file if it ends in .cs, otherwise into this directory as <ProtoPackage>.g.cs. --check then covers it too"                    type:"path" placeholder:"PATH"`
	CSharpNS      string   `name:"csharp-namespace" help:"C# namespace of the client code (default: Shard.<ProtoPackage>)"                                                                                                                placeholder:"NAMESPACE"`
	Dir           string   `                        help:"The directory the packages are resolved from (default: the current one)"                                                                                            type:"path" placeholder:"DIR"        short:"C"`
}

func (c *Cmd) Run(ctx context.Context) error {
	report, err := generate.Run(ctx, generate.Options{
		Dir: c.Dir, Packages: c.Packages, Check: c.Check, Lock: c.Lock,
		ProtoPackage: c.ProtoPackage, Proto: c.Proto, Rename: c.Rename, AllowBreaking: c.AllowBreaking,
		Released: c.Released, TypeScript: c.TypeScript, CSharp: c.CSharp, CSharpNS: c.CSharpNS,
	})
	worldtoml.WarnUnknownKeys(os.Stderr, report.UnknownKeys)

	for _, line := range report.Notes {
		fmt.Fprintln(os.Stderr, line)
	}

	if err != nil && len(report.Changed) == 0 {
		return err
	}

	if c.JSON {
		if writeErr := json.NewEncoder(os.Stdout).Encode(report); writeErr != nil {
			return writeErr
		}

		return err
	}

	for _, summary := range report.Summaries {
		printer.Infoln(summary)
	}

	for _, path := range report.Changed {
		if c.Check {
			printer.Errorf("out of date: %s", path)
		} else {
			printer.Infof("wrote %s\n", path)
		}
	}

	if err == nil {
		printer.Successf("%d generated files are up to date\n", report.Files)
	}

	return err
}
