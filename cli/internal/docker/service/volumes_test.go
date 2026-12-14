package service_test

import (
	"slices"
	"testing"

	"github.com/argus-labs/world-engine/cli/internal/docker/service"
	"github.com/argus-labs/world-engine/cli/internal/worldtoml"
)

func TestVolumeNames(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		services []worldtoml.GameService
		want     []string
	}{
		{
			name: "shards only",
			want: []string{"demo-nats-data", "demo-db-data", "demo-game-shard-journal", "demo-game-2-shard-journal"},
		},
		{
			name: "image and path services with volumes, in declaration order",
			services: []worldtoml.GameService{
				{ID: "meta", Image: "postgres:16", Volume: "/var/lib/postgresql/data"},
				{ID: "chat", Path: "services/chat", Volume: "/data"},
			},
			want: []string{
				"demo-nats-data", "demo-db-data", "demo-game-shard-journal", "demo-game-2-shard-journal",
				"demo-meta-service", "demo-chat-service",
			},
		},
		{
			name: "service without a volume contributes nothing",
			services: []worldtoml.GameService{
				{ID: "stateless", Image: "redis:7"},
				{ID: "meta", Image: "postgres:16", Volume: "/data"},
			},
			want: []string{
				"demo-nats-data", "demo-db-data", "demo-game-shard-journal", "demo-game-2-shard-journal",
				"demo-meta-service",
			},
		},
		{
			// The auto DB volume stays listed: it may predate the config_db service.
			name: "config_db service keeps the auto db volume",
			services: []worldtoml.GameService{
				{
					ID:       "postgres",
					Image:    "postgres:16",
					ConfigDB: true,
					Ports:    []int{5432},
					Volume:   "/var/lib/postgresql/data",
				},
			},
			want: []string{
				"demo-nats-data", "demo-db-data", "demo-game-shard-journal", "demo-game-2-shard-journal",
				"demo-postgres-service",
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := &service.Config{WorldToml: worldtoml.Config{
				Project: "demo",
				// A pool of two: every instance has a journal of its own.
				Shards: []worldtoml.Shard{
					{ID: "game", InstanceID: "game", Path: "shards/game"},
					{ID: "game", InstanceID: "game-2", Path: "shards/game"},
				},
				Services: tc.services,
			}}

			got := service.VolumeNames(cfg)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("VolumeNames = %v, want %v", got, tc.want)
			}
		})
	}
}
