//go:build integration

package docker

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/argus-labs/world-engine/cli/pkg/docker/service"
	worldtoml "github.com/argus-labs/world-engine/cli/pkg/toml"
)

// TestBuildCardinalImagesWithKo_BareBoneTemplate exercises the Cardinal image
// build path using the bare-bone template world project embedded in this
// repository and loads the resulting image into the local Docker daemon.
func TestBuildCardinalImagesWithKo_BareBoneTemplate(t *testing.T) {
	t.Log("This test requires a running Docker daemon and network access.")

	// Resolve the test template directory relative to this file.
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}

	pkgDir := filepath.Dir(filename)
	templateDir := filepath.Join(pkgDir, "test", "bare-bone-template")

	// Skip if template directory doesn't exist
	info, err := os.Stat(templateDir)
	if err != nil || !info.IsDir() {
		t.Skipf("bare-bone-template directory not found at %s: %v (skipping test)", templateDir, err)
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

	client, err := NewClient(cfg, nil)
	if err != nil {
		t.Skipf("skipping Cardinal integration test; Docker not available: %v", err)
	}
	defer func() {
		_ = client.Close()
	}()

	cardinalServices := service.CardinalShards(cfg)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()

	if err := client.BuildCardinalImages(ctx, cardinalServices, nil); err != nil {
		t.Fatalf("BuildCardinalImages failed for bare-bone template: %v", err)
	}
}
