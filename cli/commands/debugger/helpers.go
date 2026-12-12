package debugger

import (
	"context"
	"os"
	"sync"

	"github.com/rotisserie/eris"

	"github.com/argus-labs/world-engine/cli/internal/debug"
	"github.com/argus-labs/world-engine/cli/internal/printer"
	"github.com/argus-labs/world-engine/cli/internal/shardv2"
	"github.com/argus-labs/world-engine/cli/pkg/local"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
)

// debugTarget is one shard instance and the URL its DebugService answers on.
type debugTarget struct {
	instanceID string
	url        string
}

// resolveTargets pairs selected instances with their DebugService URLs.
func resolveTargets(dir string, instanceIDs []string) ([]debugTarget, error) {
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

	targets := make([]debugTarget, 0, len(instances))
	for _, instance := range instances {
		targets = append(targets, debugTarget{
			instanceID: instance.InstanceID,
			url:        local.ShardAPIURL(cfg.Project, instance.InstanceID),
		})
	}

	return targets, nil
}

// Connection is the flags every debug command shares: where the shard's debug service is, when
// the shard is not one of the running world's, the token it wants, and which debug service it
// speaks.
type Connection struct {
	URL      string `help:"Address of one shard's debug service, for a shard that runs outside the world started by 'world start'. For a shard on the new runtime it is the shard's management listener, not the address players reach: http://127.0.0.1:5001 unless CARDINAL_MANAGEMENT_LISTEN moves it (the shard logs it as management_address). For a shard of the first Cardinal it is its API (e.g. http://localhost:5000). Default: the shards of world.toml, through the local edge." name:"url"      placeholder:"URL"`
	Token    string `help:"Bearer token of the shard's management listener, when the shard was started with one (CARDINAL_MANAGEMENT_TOKEN). It goes with every request to a shard on the new runtime and with the question --protocol auto asks first; the first Cardinal's service is sent none."                                                                                                                                                                                           name:"token"    placeholder:"TOKEN" env:"CARDINAL_MANAGEMENT_TOKEN"`
	Protocol string `help:"Debug service to speak: v2 for a shard built on the new runtime, v1 for the first Cardinal. auto asks the shard."                                                                                                                                                                                                                                                                                                                                                  name:"protocol"                                                     default:"auto" enum:"auto,v1,v2"`
}

// targets returns the instances a command addresses: the selected shards of world.toml, or the
// one shard at the URL.
func (c Connection) targets(instanceIDs []string) ([]debugTarget, error) {
	if c.URL == "" {
		return resolveTargets("", instanceIDs)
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

// runDebugAction runs action in parallel on the shards of world.toml and reports results in
// target order.
func runDebugAction(ctx context.Context, instanceIDs []string, verb string, action debug.Action) error {
	return Connection{}.run(ctx, instanceIDs, verb, action)
}

// run runs action in parallel on the command's shards and reports results in target order.
func (c Connection) run(ctx context.Context, instanceIDs []string, verb string, action debug.Action) error {
	protocol, err := debug.ParseProtocol(c.Protocol)
	if err != nil {
		return err
	}

	targets, err := c.targets(instanceIDs)
	if err != nil {
		return err
	}

	msgs := make([]string, len(targets))
	errs := make([]error, len(targets))

	var wg sync.WaitGroup
	for i, target := range targets {
		wg.Go(func() {
			at := shardv2.Management{URL: target.url, Token: c.Token}
			msgs[i], errs[i] = action(ctx, debug.Dial(at, protocol), target.instanceID)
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
