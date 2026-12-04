// Run: cd .agents/skills/cardinal-migration/scripts && go test audit.go audit_test.go
package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const goMod = "module example.com/game\n\ngo 1.24\n"

const oldSystem = `package game

import "github.com/argus-labs/world-engine/pkg/cardinal"

type SysState struct{ cardinal.BaseSystemState }

func Sys(state *SysState) error { return nil }

func register(world *cardinal.World) { cardinal.RegisterSystem(world, Sys) }
`

func TestOldAPIReported(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{"go.mod": goMod, "game/old.go": oldSystem})

	out, code := runAudit(root)

	assert.Equal(t, `-    1  cardinal.RegisterSystem(world, fn)
        game/old.go:9
-    1  state struct embeds cardinal.BaseSystemState
        game/old.go:5`, section(t, out, "Old API and hazards"))
	assert.Equal(t, 1, code)
}

func TestIgnoredDirectoriesSkipped(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod":                  goMod,
		"testdata/old.go":         oldSystem,
		"testdata/broken.go":      "package (",
		"_scratch/old.go":         oldSystem,
		"game/nested/_old/old.go": oldSystem,
	})

	out, code := runAudit(root)

	assert.Equal(t, "- none", section(t, out, "Old API and hazards"))
	assert.Equal(t, 0, code)
}

func TestRemovedV18APIReported(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod": goMod,
		"main.go": `package main

import "github.com/argus-labs/world-engine/pkg/cardinal"

type AttackCmd struct {
	cardinal.BaseCommand
}

type SpawnSystem struct{}

func (s *SpawnSystem) Run(w *cardinal.World) {
	e := w.Create[Player]()
	w.Broadcast(Died{})
	for range w.Commands[AttackCmd]() {
	}
	for range w.Contains[Player]().Iter() {
	}
	_ = w.Entity(e.ID())
}
`,
	})

	out, code := runAudit(root)

	body := section(t, out, "Old API and hazards")
	assert.Contains(t, body, "cardinal.BaseCommand removed")
	assert.Contains(t, body, "w.Create[A]() removed")
	assert.Contains(t, body, "w.Broadcast(e) removed")
	assert.Contains(t, body, "w.Commands[T]() removed")
	assert.Contains(t, body, "w.Contains[A]() removed")
	assert.Contains(t, body, "w.Entity(id) removed")
	assert.Equal(t, 1, code)
}

func TestHarnessMovedToCardinaltestReported(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod": goMod,
		"game/main_test.go": `package game

import (
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

func TestGame(t *testing.T) {
	w := cardinal.NewTestWorld(t, func(*cardinal.World) {})
	w.Tick()
	cardinal.RunDST(t, func(*cardinal.World) {}, nil)
}
`,
	})

	out, code := runAudit(root)

	body := section(t, out, "Old API and hazards")
	assert.Contains(t, body, "cardinal.NewTestWorld moved to cardinaltest.NewTestWorld")
	assert.Contains(t, body, "cardinal.RunDST moved to cardinaltest.RunDST")
	assert.Equal(t, 1, code)
}

func TestTypedHandleLookupsChecked(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod": goMod,
		"main.go": `package main

import "github.com/argus-labs/world-engine/pkg/cardinal"

func register(w *cardinal.World) {
	w.RegisterComponent[Health]()
	w.RegisterSingleton[Config]()
	_ = w.Singleton[Config]()
	_ = w.Singleton[UnregisteredSingleton]()
	_ = w.Component[Health]()
	_ = w.Component[Position]()
	_ = w.Command[Attack]()
	_ = w.Event[Died]()
	_ = w.SystemEvent[Killed]()
}
`,
	})

	out, code := runAudit(root)

	assert.Equal(t, "- none", section(t, out, "Old API and hazards"))
	assert.Equal(t, `- component example.com/game.UnregisteredSingleton (first use main.go:9)
- component example.com/game.Position (first use main.go:11)
- command example.com/game.Attack (first use main.go:12)
- event example.com/game.Died (first use main.go:13)
- system event example.com/game.Killed (first use main.go:14)`, section(t, out, "Used but never registered"))
	assert.Equal(t, 1, code)
}

func TestPluginVariablesResolvedToConstructor(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod": goMod,
		"plugins.go": `package main

import "github.com/argus-labs/world-engine/pkg/plugin/physics2d"

var phys = physics2d.NewPlugin()
`,
		"main.go": `package main

import (
	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/plugin/lobby"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d"
)

func register(w *cardinal.World) {
	w.RegisterComponent[Health]()
	w.RegisterPlugin(phys)
	var r runner
	r.lobby = lobby.NewPlugin(lobby.Config{})
	w.RegisterPlugin(r.lobby)
	w.RegisterPlugin(noopPlugin{})
}

func spawn(w *cardinal.World) {
	id := w.Create()
	w.Component[Health]().Set(id, Health{})
	w.Component[physics2d.Transform2D]().Set(id, physics2d.Transform2D{})
	w.Component[lobby.Player]().Set(id, lobby.Player{})
}
`,
	})

	// An earlier version credited plugins in map order, so repeat the run.
	for range 20 {
		out, code := runAudit(root)
		require.Equal(t, "- none", section(t, out, "Old API and hazards"))
		require.Equal(t, "- none", section(t, out, "Used but never registered"))
		require.Equal(t, 0, code)
	}
}

func TestPluginVariableCreditsOnlyItsPackage(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod": goMod,
		"main.go": `package main

import (
	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/plugin/lobby"
	"github.com/argus-labs/world-engine/pkg/plugin/physics2d"
)

func register(w *cardinal.World) {
	w.RegisterComponent[Health]()
	lobbyPlugin := lobby.NewPlugin(lobby.Config{})
	w.RegisterPlugin(lobbyPlugin)
}

func spawn(w *cardinal.World) {
	id := w.Create()
	w.Component[Health]().Set(id, Health{})
	w.Component[physics2d.Transform2D]().Set(id, physics2d.Transform2D{})
	w.Component[lobby.Player]().Set(id, lobby.Player{})
}
`,
	})

	out, code := runAudit(root)

	assert.Equal(t, "- component github.com/argus-labs/world-engine/pkg/plugin/physics2d.Transform2D (first use main.go:18)",
		section(t, out, "Used but never registered"))
	assert.Equal(t, 1, code)
}

func TestUnresolvedPluginVariableReported(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod": goMod,
		"main.go": `package main

import "github.com/argus-labs/world-engine/pkg/cardinal"

func register(w *cardinal.World, plugin cardinal.Plugin) {
	w.RegisterComponent[Health]()
	w.RegisterPlugin(plugin)
}
`,
	})

	out, code := runAudit(root)

	assert.Equal(t, `-    1  w.RegisterPlugin(x) with x not traced to a plugin constructor: confirm which plugin
        main.go:7`, section(t, out, "Old API and hazards"))
	assert.Equal(t, 1, code)
}

func TestShardAuditReadsSharedDeclarations(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod": goMod,
		"component/health.go": `package component

type Health struct{ HP int }

func (Health) Name() string { return "health" }
`,
		"shared/player.go": `package shared

import "example.com/game/component"

type Player struct{ Health component.Health }
`,
		"shards/arena/main.go": `package main

import (
	"github.com/argus-labs/world-engine/pkg/cardinal"

	"example.com/game/component"
	"example.com/game/shared"
)

func register(w *cardinal.World) {
	w.RegisterCommand[Attack]()
	w.Create[shared.Player]()
	w.Contains[component.Health]()
}
`,
	})

	out, code := runAudit(filepath.Join(root, "shards", "arena"))

	assert.Equal(t, `-    1  component passed where an archetype belongs: wrap it in struct{ C }
        main.go:13
-    1  w.Contains[A]() removed (use cardinal.Query / Query2 / Query3 / Query4)
        main.go:13
-    1  w.Create[A]() removed (use w.Create() + Component[T].Set)
        main.go:12`, section(t, out, "Old API and hazards"))
	assert.Equal(t, "- component example.com/game/component.Health (first use main.go:12)",
		section(t, out, "Used but never registered"))
	assert.Equal(t, 1, code)
}

func TestRetractedPinReported(t *testing.T) {
	t.Parallel()
	const we = "github.com/argus-labs/world-engine"
	for _, tc := range []struct {
		name, mod string
		retracted bool
	}{
		{"v1.0.1", "require " + we + " v1.0.1\n", true},
		{"v1.0.0", "require " + we + " v1.0.0\n", true},
		{"tab separated", "require\t" + we + "\tv1.0.1\n", true},
		{"replaced with v1.0.1", "require " + we + " v0.18.0\nreplace " + we + " => " + we + " v1.0.1\n", true},
		{"replace of another version", "require " + we + " v0.18.0\nreplace " + we + " v1.0.1 => ../we\n", false},
		{"replaced with a directory", "require " + we + " v1.0.1\nreplace " + we + " => ../we\n", false},
		{"v0.18.0", "require " + we + " v0.18.0\n", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := writeTree(t, map[string]string{"go.mod": goMod + "\n" + tc.mod})

			out, code := runAudit(root)

			if tc.retracted {
				assert.Equal(t, "-    1  "+retractedPin+"\n        go.mod", section(t, out, "Old API and hazards"))
				assert.Equal(t, 1, code)
			} else {
				assert.Equal(t, "- none", section(t, out, "Old API and hazards"))
				assert.Equal(t, 0, code)
			}
		})
	}
}

func TestWorldReflectionReported(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod": goMod,
		"game/sys_test.go": `package game

import (
	"reflect"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

func initWorld(w *cardinal.World) {
	v := reflect.ValueOf(w).Elem()
	f := v.FieldByName("world")
	reflect.NewAt(f.Type(), unsafe.Pointer(f.UnsafeAddr())).Elem().MethodByName("Init").Call(nil)
}
`,
		"internal/testutil/world.go": `package testutil

import (
	"reflect"
	"testing"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/cardinaltest"
)

func Enqueue(t *testing.T) {
	tw := cardinaltest.NewTestWorld(t, func(*cardinal.World) {})
	_ = reflect.ValueOf(tw.World).Elem().FieldByName("commands")
}
`,
		"game/own_field_test.go": `package game

import (
	"reflect"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/cardinal"
)

type holder struct{ world int }

func inspect(w *cardinal.World) {
	_ = reflect.ValueOf(holder{}).FieldByName("world")
	_ = unsafe.Sizeof(w)
}
`,
	})

	out, code := runAudit(root)

	assert.Equal(t, "-    2  "+worldReflection+"\n        game/sys_test.go:12\n        internal/testutil/world.go:13",
		section(t, out, "Old API and hazards"))
	assert.Equal(t, 1, code)
}

func TestBuildConstraintsListed(t *testing.T) {
	t.Parallel()
	root := writeTree(t, map[string]string{
		"go.mod":             goMod,
		"game/a_test.go":     "//go:build integration\n\npackage game\n",
		"game/b_test.go":     "//go:build integration && release\n\npackage game\n",
		"game/c_test.go":     "//go:build !integration && (linux || !linux)\n\npackage game\n",
		"game/d.go":          "//go:build release || go1.1\n\npackage game\n",
		"game/e.go":          "//go:build !release\n\npackage game\n",
		"game/f.go":          "package game\n\n//go:build notaconstraint\n",
		"game/g_test.go":     "//go:build ignore\n\npackage game\n",
		"testdata/h_test.go": "//go:build skipped\n\npackage game\n",
	})

	out, code := runAudit(root)

	assert.Equal(t, "- integration (1)\n- integration && release (1)",
		section(t, out, "Build constraints default builds skip (go vet and go test with -tags satisfying each)"))
	assert.Equal(t, 0, code)
}

func writeTree(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, src := range files {
		path := filepath.Join(root, filepath.FromSlash(name))
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o750))
		require.NoError(t, os.WriteFile(path, []byte(src), 0o600))
	}
	return root
}

func runAudit(root string) (string, int) {
	var out bytes.Buffer
	code := run(root, &out)
	return out.String(), code
}

// section returns the lines under the "## title" heading of the report.
func section(t *testing.T, out, title string) string {
	t.Helper()
	_, rest, ok := strings.Cut(out, "## "+title+"\n")
	require.True(t, ok, "no section %q in:\n%s", title, out)
	body, _, _ := strings.Cut(rest, "\n\n")
	return body
}
