// Package generate updates or checks wire outputs for a shard or a whole project.
package generate

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/argus-labs/world-engine/world/wire"
	"github.com/argus-labs/world-engine/world/wiregen"

	"github.com/argus-labs/world-engine/cli/internal/shardbin"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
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
	Files       int      `json:"files"`
	Changed     []string `json:"changed"`
	Summaries   []string `json:"-"`
	Notes       []string `json:"-"`
	UnknownKeys []string `json:"-"`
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

	renames, err := parseRenames(c.Rename)
	if err != nil {
		return Report{}, err
	}

	var files wiregen.Files

	report := Report{Changed: []string{}, UnknownKeys: c.config.UnknownKeys}
	outputs := map[string]bool{}

	for _, group := range groups {
		if err := ctx.Err(); err != nil {
			return Report{}, err
		}

		result, err := c.prepare(ctx, group, renames, &report)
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
		files = append(files, result.Files...)
	}

	report.Files = len(files)

	report.Changed = append(report.Changed, files.Stale()...)
	if c.Check {
		if len(report.Changed) > 0 {
			return report, ErrDrift
		}

		return report, nil
	}

	if err := ctx.Err(); err != nil {
		return Report{}, err
	}

	if err := files.Write(); err != nil {
		return Report{}, fmt.Errorf("write generated files: %w", err)
	}

	return report, nil
}

type project struct {
	Options

	root   string
	config worldtoml.Config
}

// Resolve configured paths against the project even when invoked with -C.
// Explicit destinations override only their own language.
func loadProject(c Options) (project, error) {
	root, err := worldtoml.ProjectDir(c.Dir)
	if err != nil {
		return project{}, err
	}

	cfg, err := worldtoml.LoadDir(root)
	if errors.Is(err, os.ErrNotExist) {
		return project{Options: c}, nil
	}

	if err != nil {
		return project{}, fmt.Errorf("read generation settings: %w", err)
	}

	// Explicit package patterns are relative to the caller. The paths in
	// world.toml (including client outputs) always belong to its directory.
	if len(c.Packages) == 0 {
		c.Dir = root
	}

	target := func(flag, path string) string {
		if flag != "" || path == "" {
			return flag
		}

		if filepath.IsAbs(path) {
			return path
		}

		return filepath.Join(root, path)
	}
	c.TypeScript = target(c.TypeScript, cfg.Clients.TypeScript)
	c.CSharp = target(c.CSharp, cfg.Clients.CSharp)

	return project{Options: c, root: root, config: cfg}, nil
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

func (c project) prepare(
	ctx context.Context, packages []string, renames []wire.Rename, report *Report,
) (*wiregen.Result, error) {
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
		return nil, formatBreakingError(result.Findings, err, c.Check)
	}

	if err != nil {
		return nil, fmt.Errorf("world gen: %w", err)
	}

	if err := c.addClients(result); err != nil {
		return nil, err
	}

	if err := c.checkReleased(ctx, result, report); err != nil {
		return nil, err
	}

	return result, nil
}

// formatBreakingError formats a breaking schema error so findings always come before drift
// guidance (avoiding a misleading leading "run `world gen`" on breaking changes).
func formatBreakingError(findings []wire.Finding, err error, check bool) error {
	details := make([]string, 0, len(findings))
	for _, f := range findings {
		details = append(details, f.String())
	}

	breaking := fmt.Errorf("%s: %w", strings.Join(details, "\n"), err)

	if check {
		return fmt.Errorf("%w: %w", breaking, ErrDrift)
	}

	return fmt.Errorf(
		"pass --rename FROM=TO for a rename, or --allow-breaking to accept the change: %w",
		breaking,
	)
}

// A revision alone permits a newly introduced shard. An explicit old path
// asks for a particular lock, so a typo must not silently skip the comparison.
func (c Options) checkReleased(ctx context.Context, result *wiregen.Result, report *Report) error {
	for _, spec := range c.Released {
		released, where, err := wiregen.ReleasedLock(ctx, c.Dir, result.LockPath, spec)
		if err != nil {
			return fmt.Errorf("--released %s: %w", spec, err)
		}

		if released == nil {
			if strings.Contains(spec, ":") {
				return fmt.Errorf("--released %s: no lock at the specified path", where)
			}

			report.Notes = append(
				report.Notes,
				fmt.Sprintf("! %s does not exist: nothing released there to check the lineage against", where),
			)

			continue
		}

		if err := result.Lock.CheckLineage(released); err != nil {
			return fmt.Errorf("--released %s: %w", where, err)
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

	opts := c.clientOptions(result.LockPath)

	if c.CSharp != "" {
		if err := result.AddCSharp(wiregen.CSharpOptions{
			Path: c.CSharp, ProtoPackage: c.ProtoPackage, Namespace: c.CSharpNS,
			GameID: opts.GameID, ShardID: opts.ShardID, AuthURL: opts.AuthURL,
		}); err != nil {
			return fmt.Errorf("generate C# client: %w", err)
		}
	}

	if c.TypeScript != "" {
		if err := result.AddTypeScript(c.TypeScript, c.ProtoPackage, opts); err != nil {
			return fmt.Errorf("generate TypeScript client: %w", err)
		}
	}

	return nil
}

// parseRenames reads rename notes written as FROM=TO.
func parseRenames(notes []string) ([]wire.Rename, error) {
	renames := make([]wire.Rename, 0, len(notes))

	for _, note := range notes {
		from, to, ok := strings.Cut(note, "=")
		from, to = strings.TrimSpace(from), strings.TrimSpace(to)

		if !ok || from == "" || to == "" {
			return nil, fmt.Errorf("--rename %q: want FROM=TO, such as combat.Health.HP=Current", note)
		}

		renames = append(renames, wire.Rename{From: from, To: to})
	}

	return renames, nil
}

// clientOptions matches the lock's directory to the nearest declared shard.
// Generated bindings carry public auth defaults only. Shard addresses are deployment-specific.
func (c project) clientOptions(lockPath string) wiregen.ClientProject {
	var opts wiregen.ClientProject

	cfg := c.config

	var closest string

	for _, shard := range cfg.Shards {
		dir := shardbin.PackageOf(shard)
		if !filepath.IsAbs(dir) {
			dir = filepath.Join(c.root, dir)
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

	return opts
}
