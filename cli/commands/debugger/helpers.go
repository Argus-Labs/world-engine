package debugger

import (
	"context"
	"os"
	"sync"

	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/printer"
	"github.com/argus-labs/world-engine/cli/internal/shardv2"
	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	"github.com/argus-labs/world-engine/cli/pkg/local"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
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
	at  shardv2.Management
	api string
}

// managementLookup finds the management listener of an instance of a project's world.
type managementLookup func(ctx context.Context, project, instance string) (shardv2.Management, error)

// dockerManagement reads an instance's management listener from its container.
func dockerManagement(ctx context.Context, project, instance string) (shardv2.Management, error) {
	dc, err := docker.NewClient(&service.Config{WorldToml: worldtoml.Config{Project: project}}, nil)
	if err != nil {
		return shardv2.Management{}, err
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

// Connection is the flags every debug command shares: where the shard's debug service is, when
// the shard is not one of the running world's, the token it wants, and which debug service it
// speaks.
type Connection struct {
	URL      string `help:"Address of one shard's debug service, for a shard that runs outside the world started by 'world start'. For a shard on the new runtime it is the shard's management listener, not the address players reach: http://127.0.0.1:5001 unless CARDINAL_MANAGEMENT_LISTEN moves it (the shard logs it as management_address). For a shard of the first Cardinal it is its API (e.g. http://localhost:5000). Default: the shards of world.toml, each at the management listener its container publishes, with the token the container keeps, or for a shard of the first Cardinal through the local edge." name:"url"      placeholder:"URL"`
	Token    string `help:"Bearer token of the shard's management listener, when the shard was started with one (CARDINAL_MANAGEMENT_TOKEN). It goes with every request to a shard on the new runtime and with the question --protocol auto asks first; the first Cardinal's service is sent none. Only with --url: the shards of world.toml use their containers' tokens."                                                                                                                                                                                                                                                     name:"token"    placeholder:"TOKEN" env:"CARDINAL_MANAGEMENT_TOKEN"`
	Protocol string `help:"Debug service to speak: v2 for a shard built on the new runtime, v1 for the first Cardinal. auto asks the shard."                                                                                                                                                                                                                                                                                                                                                                                                                                                                                    name:"protocol"                                                     default:"auto" enum:"auto,v1,v2"`

	// management finds an instance's management listener. Nil reads it from the instance's
	// container.
	management managementLookup
}

// targets returns the instances a command addresses: the selected shards of world.toml, or the
// one shard at the URL.
func (c Connection) targets(ctx context.Context, instanceIDs []string) ([]debugTarget, error) {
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

	msgs := make([]string, len(targets))
	errs := make([]error, len(targets))

	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Go(func() {
			client := debug.Dial(shardv2.Management{URL: target.url, Token: c.Token}, protocol)
			if target.api != "" {
				// An instance of the world: the token is its container's.
				client = debug.DialInstance(target.at, target.api, protocol)
			}

			msgs[i], errs[i] = action(ctx, client, target.instanceID)
		})
	}

	wg.Wait()

	failures := 0

	for i, target := range targets {
		if errs[i] != nil {
			failures++

			printer.Errorf("Failed to %s instance %q (%s): %v\n",
				verb, target.instanceID, target.url, errs[i])

			continue
		}

		printer.Successf("%s\n", msgs[i])
	}

	if failures > 0 {
		return eris.Errorf("%d of %d instance(s) failed to %s", failures, len(targets), verb)
	}

	return nil
}
