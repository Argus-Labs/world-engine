// Package generate updates or checks wire outputs for a shard or a whole project.
package generate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/pkg/world/wire"
	"github.com/argus-labs/world-engine/pkg/world/wiregen"

	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/pkg/worldtoml"
)

// ErrDrift is returned by `world gen --check` when a generated file is missing or out of date.
var ErrDrift = errors.New("generated files are out of date; run `world gen` and commit the result")

// Options selects one schema by explicit package patterns or all schemas in Dir.
type Options struct {
	Dir           string
	Packages      []string
	Check         bool
	Lock          string
	ProtoPackage  string
	Proto         string
	Rename        []string
	AllowBreaking bool
	Released      []string
	TypeScript    string
	CSharp        string
	CSharpNS      string
}

// Report lists the files that need updating in check mode, or were written in write mode.
type Report struct {
	Files     int      `json:"files"`
	Changed   []string `json:"changed"`
	Summaries []string `json:"-"`
	Notes     []string `json:"-"`
}

// Run validates all locks before writing any of them. An explicit package
// list always names a single schema, even when the project has multiple shards.
func Run(ctx context.Context, opts Options) (Report, error) {
	c, err := loadProject(opts)
	if err != nil {
		return Report{}, err
	}

	groups, err := c.groups()
	if err != nil {
		return Report{}, err
	}

	var results []*wiregen.Result

	report := Report{Changed: []string{}}
	outputs := map[string]bool{}

	for _, group := range groups {
		if err := ctx.Err(); err != nil {
			return Report{}, err
		}

		result, err := c.prepare(ctx, group, &report)
		if err != nil {
			return Report{}, err
		}

		for _, file := range result.Files {
			if outputs[file.Path] {
				return Report{}, fmt.Errorf("multiple shards generate %s; name the packages explicitly", file.Path)
			}

			outputs[file.Path] = true
		}

		report.Summaries = append(report.Summaries, strings.TrimSpace(result.Summary()))
		report.Files += len(result.Files)
		report.Changed = append(report.Changed, result.Stale()...)
		results = append(results, result)
	}

	if c.Check {
		if len(report.Changed) > 0 {
			return report, ErrDrift
		}

		return report, nil
	}

	if err := ctx.Err(); err != nil {
		return Report{}, err
	}

	for _, result := range results {
		for _, file := range result.Files {
			if file.Stale {
				if err := os.MkdirAll(filepath.Dir(file.Path), 0o755); err != nil {
					return report, eris.Wrap(err, "create output directory")
				}
			}
		}

		if err := result.Write(); err != nil {
			return Report{}, eris.Wrap(err, "write generated files")
		}
	}

	return report, nil
}

type project struct {
	Options

	config worldtoml.Config
}

// Resolve configured paths against the project even when invoked with -C.
// Explicit destinations override only their own language.
func loadProject(c Options) (project, error) {
	cfg, err := worldtoml.LoadDir(c.Dir)
	if errors.Is(err, os.ErrNotExist) {
		return project{Options: c}, nil
	}

	if err != nil {
		return project{}, eris.Wrap(err, "read generation settings")
	}

	target := func(flag, path string) string {
		if flag != "" || path == "" {
			return flag
		}

		if filepath.IsAbs(path) {
			return path
		}

		return filepath.Join(c.Dir, path)
	}
	c.TypeScript = target(c.TypeScript, cfg.Clients.TypeScript)
	c.CSharp = target(c.CSharp, cfg.Clients.CSharp)

	return project{Options: c, config: cfg}, nil
}

func (c project) groups() ([][]string, error) {
	if len(c.Packages) > 0 {
		return [][]string{c.Packages}, nil
	}

	patterns := shardbin.Patterns(c.config)
	if len(patterns) == 0 {
		return [][]string{{"."}}, nil
	}

	if len(patterns) > 1 &&
		(c.Lock != "" || c.Proto != "" || c.ProtoPackage != "" ||
			strings.HasSuffix(c.CSharp, ".cs") || c.CSharpNS != "" || len(c.Rename) > 0 || c.AllowBreaking) {
		return nil, errors.New(
			"name one shard's packages for schema changes or custom output, e.g. world gen ./shards/game/... from the project root",
		)
	}

	groups := make([][]string, len(patterns))
	for i, pattern := range patterns {
		groups[i] = []string{pattern}
	}

	return groups, nil
}

func (c project) prepare(ctx context.Context, packages []string, report *Report) (*wiregen.Result, error) {
	renames, err := parseRenames(c.Rename)
	if err != nil {
		return nil, err
	}

	result, err := wiregen.Generate(wiregen.Options{
		Dir:           c.Dir,
		Patterns:      packages,
		LockPath:      c.Lock,
		ProtoPackage:  c.ProtoPackage,
		ProtoPath:     c.Proto,
		Renames:       renames,
		AllowBreaking: c.AllowBreaking && !c.Check,
	})
	if errors.Is(err, wiregen.ErrBreaking) && result != nil {
		var details []string
		for _, f := range result.Findings {
			details = append(details, f.String())
		}

		err = eris.Wrap(err, strings.Join(details, "\n"))

		if c.Check {
			return nil, eris.Wrap(ErrDrift, err.Error())
		}

		return nil, eris.Wrap(err, "pass --rename FROM=TO for a rename, or --allow-breaking to accept the change")
	}

	if err != nil {
		return nil, eris.Wrap(err, "world gen")
	}

	if err := c.addClients(result); err != nil {
		return nil, err
	}

	if err := c.checkReleased(ctx, result, report); err != nil {
		return nil, err
	}

	return result, nil
}

// checkReleased requires the lock to descend from each released lock. A revision with no lock at
// the path is reported and skipped: nothing was released there.
func (c Options) checkReleased(ctx context.Context, result *wiregen.Result, report *Report) error {
	for _, spec := range c.Released {
		released, where, err := wiregen.ReleasedLock(ctx, c.Dir, result.LockPath, spec)
		if err != nil {
			return eris.Wrapf(err, "--released %s", spec)
		}

		if released == nil {
			report.Notes = append(
				report.Notes,
				fmt.Sprintf("! %s does not exist: nothing released there to check the lineage against", where),
			)

			continue
		}

		if err := result.Lock.CheckLineage(released); err != nil {
			return eris.Wrapf(err, "--released %s", where)
		}

		report.Notes = append(report.Notes, fmt.Sprintf("descends from %s (revision %s)", where, released.Revision()))
	}

	return nil
}

// addClients includes each requested binding in the same drift and collision checks.
func (c project) addClients(result *wiregen.Result) error {
	if c.CSharp == "" && c.TypeScript == "" {
		return nil
	}

	opts, err := c.clientOptions(result.LockPath)
	if err != nil {
		return err
	}

	if c.CSharp != "" {
		if err := result.AddCSharp(wiregen.CSharpOptions{
			Path: c.CSharp, ProtoPackage: c.ProtoPackage, Namespace: c.CSharpNS,
			GameID: opts.GameID, ShardID: opts.ShardID, AuthURL: opts.AuthURL,
		}); err != nil {
			return eris.Wrap(err, "generate C# client")
		}
	}

	if c.TypeScript != "" {
		if err := result.AddTypeScript(c.TypeScript, c.ProtoPackage, opts); err != nil {
			return eris.Wrap(err, "generate TypeScript client")
		}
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

// clientOptions matches the lock's directory to the nearest declared shard.
// Generated bindings carry public auth defaults only. Shard addresses are deployment-specific.
func (c project) clientOptions(lockPath string) (wiregen.ClientProject, error) {
	var opts wiregen.ClientProject

	cfg := c.config

	root, err := filepath.Abs(c.Dir)
	if err != nil {
		return opts, eris.Wrap(err, "resolve project path")
	}

	var closest string

	for _, shard := range cfg.Shards {
		dir := shardbin.PackageOf(shard)
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(root, dir)
		}

		rel, err := filepath.Rel(dir, lockPath)
		if err != nil || !filepath.IsLocal(rel) || len(dir) <= len(closest) {
			continue
		}

		closest = dir
		opts.ShardID = shard.ID
	}

	if closest != "" {
		opts.GameID = cfg.Organization + "/" + cfg.Project
		if cfg.Auth.Mode == worldtoml.AuthModeArgus {
			opts.AuthURL = cfg.Auth.URL
		}
	}

	return opts, nil
}
