package debugger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"

	"github.com/alecthomas/kong"

	"github.com/argus-labs/world-engine/cli/internal/clierr"
	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/local"
	"github.com/argus-labs/world-engine/cli/internal/printer"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

const telemetryInstancesKey = "instances"

// debugTarget is one shard instance and where its DebugService answers.
type debugTarget struct {
	instanceID string
	// url is where the action goes, as the report names it: the management listener of an
	// instance of the world when its container publishes one, its address through the edge when
	// not, or the URL --url gave.
	url string
	// at and api are set for an instance of the world: its management listener with the token its
	// container keeps, and its address through the edge, where a shard of the first Cardinal
	// serves the service.
	at  shardclient.Management
	api string
}

// managementLookup finds the management listener of an instance of a project's world.
type managementLookup func(ctx context.Context, project, instance string) (shardclient.Management, error)

// resolveTargets pairs selected instances with where their DebugService answers. An instance
// whose management listener lookup cannot find (no container, or one an older CLI created) is
// asked at its edge address only.
func resolveTargets(
	ctx context.Context, dir string, instanceIDs []string, lookup managementLookup,
) ([]debugTarget, error) {
	root, err := worldtoml.ProjectDir(dir)
	if err != nil {
		return nil, err
	}

	cfg, err := worldtoml.LoadDir(root)
	if err != nil {
		return nil, fmt.Errorf("failed to load %s: %w", worldtoml.FileName, err)
	}

	worldtoml.WarnUnknownKeys(os.Stderr, cfg.UnknownKeys)

	instances, err := cfg.ResolveInstanceIDs(instanceIDs)
	if err != nil {
		return nil, err
	}

	if lookup == nil {
		// Open one Docker client for every instance instead of dialing per instance.
		dc, err := docker.NewClient(&service.Config{WorldToml: worldtoml.Config{Project: cfg.Project}}, nil)
		if err == nil {
			defer dc.Close()

			lookup = func(ctx context.Context, project, instance string) (shardclient.Management, error) {
				return local.ShardManagement(ctx, dc, project, instance)
			}
		}
	}

	targets := make([]debugTarget, 0, len(instances))
	for _, instance := range instances {
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		api := local.ShardAPIURL(cfg.Project, instance.InstanceID)
		target := debugTarget{instanceID: instance.InstanceID, url: api, api: api}

		if lookup != nil {
			at, err := lookup(ctx, cfg.Project, instance.InstanceID)
			if err == nil {
				target.url, target.at = at.URL, at
			} else if ctx.Err() != nil {
				return nil, ctx.Err()
			}
		}

		targets = append(targets, target)
	}

	return targets, nil
}

// Connection selects the protocol used by the tick controls.
type Connection struct {
	Endpoint `embed:"" set:"dockerScope=Use every Docker instance in this project"`

	Protocol string `help:"Debug protocol (v1 for Cardinal)" default:"auto" enum:"auto,v1,v2"`
}

// Endpoint selects a management listener or the Docker project's instances.
type Endpoint struct {
	Docker    bool     `help:"${dockerScope=Use the only Docker instance in this project}" xor:"destination"`
	Instances []string `help:"Target a Docker instance by ID"                                                name:"instance" aliases:"shards,shard-id,instances" placeholder:"ID"    sep:"none"`
	Local     bool     `help:"Use the local dev server"                                    xor:"destination"                                                                                    hidden:""`
	URL       string   `help:"Management URL for a custom server"                          xor:"destination" name:"url"                                          placeholder:"URL"`
	Token     string   `help:"Management token for a local or custom server"                                                                                     placeholder:"TOKEN"                      env:"WORLD_MANAGEMENT_TOKEN"`
	JSON      bool     `help:"Print machine-readable JSON"                                                   name:"json"`

	// management finds an instance's management listener. Nil reads it from the instance's
	// container.
	management managementLookup
}

// AfterApply preserves the Docker default of debug and db after Kong has
// checked the explicit targets. Only legacy tick controls may label a URL.
func (c *Endpoint) AfterApply(vars kong.Vars, ctx *kong.Context) error {
	if err := validateNonEmptyFlags(ctx); err != nil {
		return err
	}

	if err := c.normalizeInstances(); err != nil {
		return err
	}

	legacy := vars["legacyDebug"] == "true"
	if c.Local || c.URL != "" {
		if len(c.Instances) > 0 && !legacy {
			return errors.New("--instance selects a Docker shard and cannot be combined with --url or --local")
		}
	} else if legacy || len(c.Instances) > 0 {
		c.Docker = true
	}

	return nil
}

func validateNonEmptyFlags(ctx *kong.Context) error {
	for _, arg := range ctx.Path {
		if arg.Flag == nil || arg.Resolved {
			continue
		}

		switch arg.Flag.Name {
		case "url", "api", "player":
			if value, ok := ctx.FlagValue(arg.Flag).(string); ok && strings.TrimSpace(value) == "" {
				return fmt.Errorf("--%s needs a value", arg.Flag.Name)
			}
		}
	}

	return nil
}

// Kong drops empty comma-separated values. An empty --instance must
// never turn a targeted reset into a reset of every Docker instance.
func (c *Endpoint) normalizeInstances() error {
	if len(c.Instances) == 0 {
		return nil
	}

	c.Instances = strings.Split(strings.Join(c.Instances, ","), ",")
	for i, id := range c.Instances {
		c.Instances[i] = strings.TrimSpace(id)
		if c.Instances[i] == "" {
			return errors.New("--instance needs a Docker instance ID")
		}
	}

	return nil
}

// devURL accepts the same loopback listeners as world dev. Never turn an
// implicit local command into a remote request, even with a shared shell env.
func devURL(key, fallback, flag string) (string, error) {
	address := os.Getenv(key)
	if address == "" {
		return "http://" + fallback, nil
	}

	host, port, err := net.SplitHostPort(address)

	number, portErr := strconv.ParseUint(port, 10, 16)
	if err != nil || portErr != nil || number == 0 {
		return "", fmt.Errorf("%s needs a fixed port. Pass %s with the URL printed by world dev", key, flag)
	}

	switch host {
	case "", "0.0.0.0":
		host = "127.0.0.1"
	case "::":
		host = "::1"
	case "localhost":
	default:
		if !net.ParseIP(host).IsLoopback() {
			return "", fmt.Errorf("%s is not a loopback listener. Pass %s explicitly", key, flag)
		}
	}

	return "http://" + net.JoinHostPort(host, port), nil
}

// targets never falls back to another server when the selected one is unavailable.
func (c *Endpoint) targets(ctx context.Context) ([]debugTarget, error) {
	if c.Docker {
		return resolveTargets(ctx, "", c.Instances, c.management)
	}

	url := c.URL
	if url == "" {
		var err error

		url, err = devURL("WORLD_MANAGEMENT_LISTEN", "127.0.0.1:5001", "--url")
		if err != nil {
			return nil, clierr.WithExitCode(err, clierr.ExitUsage)
		}
	}

	// Legacy tick controls accepted one instance name as a label for a URL.
	if len(c.Instances) > 1 {
		return nil, fmt.Errorf("--url addresses one shard, and %d were named", len(c.Instances))
	}

	id := url
	if len(c.Instances) == 1 {
		id = c.Instances[0]
	}

	return []debugTarget{{instanceID: id, url: url}}, nil
}

// A local connection failure is often the first command in a new terminal.
func (c *Endpoint) managementError(err error) error {
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "dial" && !c.Docker && c.URL == "" {
		return fmt.Errorf("%w. Start 'world dev' or choose a Docker shard with --instance ID", err)
	}

	return err
}

type targetResult struct {
	debug.Result

	Instance string `json:"instance"`
	OK       bool   `json:"ok"`
}

// run runs action in parallel on the command's shards and reports results in target order.
func (c *Connection) run(ctx context.Context, verb string, action debug.Action) error {
	protocol, err := debug.ParseProtocol(c.Protocol)
	if err != nil {
		return err
	}

	targets, err := c.targets(ctx)
	if err != nil {
		return err
	}

	results := c.runTargets(ctx, targets, protocol, action)

	return c.reportResults(results, verb)
}

func (c *Connection) runTargets(
	ctx context.Context,
	targets []debugTarget,
	protocol debug.Protocol,
	action debug.Action,
) []targetResult {
	results := make([]targetResult, len(targets))

	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Go(func() {
			client := debug.Dial(shardclient.Management{URL: target.url, Token: c.Token}, protocol)
			if target.api != "" {
				// An instance of the world: the token is its container's.
				client = debug.DialInstance(target.at, target.api, protocol)
			}

			outcome, err := action(ctx, client, target.instanceID)
			if err != nil {
				outcome.Message = c.managementError(err).Error()
			}

			results[i] = targetResult{Result: outcome, Instance: target.instanceID, OK: err == nil}
		})
	}

	wg.Wait()

	return results
}

func (c *Connection) reportResults(results []targetResult, verb string) error {
	if c.JSON {
		if err := json.NewEncoder(os.Stdout).Encode(results); err != nil {
			return err
		}
	}

	failures := 0

	for _, r := range results {
		if !r.OK {
			failures++
		}

		if c.JSON {
			continue
		}

		if r.OK {
			printer.Successf("%s\n", r.Message)
		} else {
			fmt.Fprintf(os.Stderr, "Failed to %s instance %q: %s\n", verb, r.Instance, r.Message)
		}
	}

	if failures > 0 {
		return fmt.Errorf("%d of %d instance(s) failed to %s", failures, len(results), verb)
	}

	return nil
}
