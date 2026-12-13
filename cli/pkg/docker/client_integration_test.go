//go:build integration

package docker_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/pkg/docker"
	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
	"github.com/argus-labs/world-engine/cli/pkg/worldscaffold"
)

// TestBuildWorldImages_BareBoneTemplate builds the real starter against this checkout.
// Vendor in the disposable project because Docker cannot follow a local replace outside it.
func TestBuildWorldImages_BareBoneTemplate(t *testing.T) {
	root, err := filepath.Abs("../../..")
	require.NoError(t, err)
	bare, err := worldscaffold.GetTemplateByName("bare")
	require.NoError(t, err)
	templateDir := filepath.Join(t.TempDir(), "test-world")
	_, err = worldscaffold.Instantiate(t.Context(), *bare, worldscaffold.Source{Dir: root}, templateDir)
	require.NoError(t, err)

	for _, step := range []string{"tidy", "vendor"} {
		cmd := exec.CommandContext(t.Context(), "go", "mod", step)
		cmd.Dir = templateDir

		cmd.Env = append(os.Environ(), "GOWORK=off")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "go mod %s: %s", step, out)
	}

	// Load the template world.toml.
	worldCfg, err := worldtoml.LoadDir(templateDir)
	if err != nil {
		t.Fatalf("failed to load template world.toml: %v", err)
	}

	cfg := &service.Config{
		RootDir:   templateDir,
		Debug:     true,
		NATSURL:   service.NatsURL(worldCfg.Project),
		WorldToml: worldCfg,
	}

	client, err := docker.NewClient(cfg, nil)
	if err != nil {
		t.Skipf("skipping World integration test; Docker not available: %v", err)
	}
	defer func() {
		_ = client.Close()
	}()

	worldServices := service.WorldShards(cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	if err := client.BuildWorldImages(ctx, worldServices, nil); err != nil {
		t.Fatalf("BuildWorldImages failed for bare-bone template: %v", err)
	}
}
