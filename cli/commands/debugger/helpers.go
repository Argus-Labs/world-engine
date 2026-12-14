package debugger

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"

	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/docker"
	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/local"
	"github.com/argus-labs/world-engine/cli/internal/printer"
	"github.com/argus-labs/world-engine/cli/internal/shardclient"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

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

// dockerManagement reads an instance's management listener from its container.
func dockerManagement(ctx context.Context, project, instance string) (shardclient.Management, error) {
	dc, err := docker.NewClient(&service.Config{WorldToml: worldtoml.Config{Project: project}}, nil)
	if err != nil {
		return shardclient.Management{}, err
	}
	defer dc.Close()

	return local.ShardManagement(ctx, dc, project, instance)
}

// resolveTargets pairs selected instances with where their DebugService answers. An instance
// whose management listener lookup cannot find (no container, or one an older CLI created) is
// asked at its edge address only.
func resolveTargets(
	ctx context.Context, dir string, instanceIDs []string, lookup managementLookup,
) ([]debugTarget, error) {
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, eris.Wrap(err, "failed to get current directory")
		}

		dir = wd
	}

	cfg, err := worldtoml.LoadDir(dir)
	if err != nil {
		return nil, eris.Wrapf(err, "failed to load %s", worldtoml.FileName)
	}

	instances, err := cfg.ResolveInstanceIDs(instanceIDs)
	if err != nil {
		return nil, err
	}

	if lookup == nil {
		lookup = dockerManagement
	}

	targets := make([]debugTarget, 0, len(instances))
	for _, instance := range instances {
		api := local.ShardAPIURL(cfg.Project, instance.InstanceID)
		target := debugTarget{instanceID: instance.InstanceID, url: api, api: api}

		if at, err := lookup(ctx, cfg.Project, instance.InstanceID); err == nil {
			target.url, target.at = at.URL, at
		}

		targets = append(targets, target)
	}

	return targets, nil
}

// Connection selects the protocol used by the tick controls.
type Connection struct {
	Endpoint `embed:""`

	Protocol string `help:"Debug protocol (v1 for Cardinal)" default:"auto" enum:"auto,v1,v2"`
}

// Endpoint selects a management listener or the Docker project's instances.
type Endpoint struct {
	Local bool   `help:"Target world dev on 127.0.0.1:5001"                           xor:"destination"`
	URL   string `help:"Target one management listener instead of the Docker project" xor:"destination" name:"url"  placeholder:"URL"`
	Token string `help:"Management token for --url or --local"                                                                        env:"WORLD_MANAGEMENT_TOKEN"`
	JSON  bool   `help:"Print machine-readable JSON"                                                    name:"json"`

	// management finds an instance's management listener. Nil reads it from the instance's
	// container.
	management managementLookup
}

// targets returns the instances a command addresses: the selected shards of world.toml, or the
// one shard at the URL.
func (c Endpoint) targets(ctx context.Context, instanceIDs []string) ([]debugTarget, error) {
	if c.Local {
		c.URL = "http://127.0.0.1:5001"
	}

	if c.URL == "" {
		return resolveTargets(ctx, "", instanceIDs, c.management)
	}

	// A URL is one shard. Its name is only how the result is reported.
	switch len(instanceIDs) {
	case 0:
		return []debugTarget{{instanceID: c.URL, url: c.URL}}, nil
	case 1:
		return []debugTarget{{instanceID: instanceIDs[0], url: c.URL}}, nil
	default:
		return nil, eris.Errorf("--url addresses one shard, and %d were named", len(instanceIDs))
	}
}

// run runs action in parallel on the command's shards and reports results in target order.
func (c Connection) run(ctx context.Context, instanceIDs []string, verb string, action debug.Action) error {
	protocol, err := debug.ParseProtocol(c.Protocol)
	if err != nil {
		return err
	}

	targets, err := c.targets(ctx, instanceIDs)
	if err != nil {
		return err
	}

	type result struct {
		debug.Result

		Instance string `json:"instance"`
		OK       bool   `json:"ok"`
	}

	results := make([]result, len(targets))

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
				outcome.Message = err.Error()
			}

			results[i] = result{Result: outcome, Instance: target.instanceID, OK: err == nil}
		})
	}

	wg.Wait()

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
		return eris.Errorf("%d of %d instance(s) failed to %s", failures, len(targets), verb)
	}

	return nil
}
