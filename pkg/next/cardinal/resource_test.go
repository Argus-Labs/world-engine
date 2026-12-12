package cardinal_test

import (
	"context"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
)

// resIndex is a derived resource: the sum of every hpComp row, rebuilt from the table the first
// time it is used after it was invalidated.
type resIndex struct {
	built       bool
	sum         int32
	builds      int
	invalidated int
}

func (r *resIndex) Invalidate() {
	r.built = false
	r.invalidated++
}

func (r *resIndex) Built() bool {
	return r.built
}

type resCmd struct {
	Panic, Reset bool
}

type resSum struct{ Sum int32 }

// resUser rebuilds the index when it has to, at a fixed point in the tick, and uses it.
type resUser struct {
	HP    cardinal.Read[hpComp]
	Index cardinal.Res[*resIndex]
	Out   cardinal.WriteSingleton[resSum]
	Cmds  cardinal.Cmds[resCmd]
	Reset cardinal.Reset
}

func (s resUser) Run(cardinal.Tick) {
	index := s.Index.Get()
	if !index.built {
		index.sum = 0
		for _, hp := range s.HP.All() {
			index.sum += hp.Current
		}

		index.built = true
		index.builds++
	}

	s.Out.Set(resSum{Sum: index.sum})

	s.Cmds.Each(func(c cardinal.Cmd[resCmd]) error {
		if c.Body.Panic {
			panic("boom")
		}

		if c.Body.Reset {
			s.Reset.Request()
		}

		return nil
	})
}

// resPeer is a second system holding the same resource.
type resPeer struct {
	Index cardinal.Res[*resIndex]
}

func (resPeer) Run(cardinal.Tick) {}

type resSeed struct {
	Index cardinal.Res[*resIndex]
	HP    cardinal.Write[hpComp]
	World cardinal.Entities
}

func (s resSeed) Run(cardinal.Tick) {
	s.HP.Set(s.World.Spawn("world"), hpComp{Current: 10, Max: 10})
}

func resModule(index **resIndex) cardinal.ModuleDef {
	return cardinal.Module("res",
		cardinal.Component[hpComp](),
		cardinal.Singleton[resSum](),
		cardinal.Command[resCmd](),
		cardinal.Resource(func() *resIndex {
			*index = &resIndex{}
			return *index
		}),
		cardinal.Init[resSeed](),
		cardinal.System[resUser](),
		cardinal.System[resPeer](),
	)
}

// TestDerivedResourceInvalidation pins when the shard tells a derived resource to forget what it
// holds: on Load, on Restore, when a tick aborts, when a tick resets the run, and when the host
// asks. Between those, the one instance is kept from tick to tick.
func TestDerivedResourceInvalidation(t *testing.T) {
	t.Parallel()

	var index *resIndex

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, resModule(&index))
	require.NoError(t, err)
	require.NotNil(t, index)

	alice := cardinal.PlayerIdentity("alice")
	tick := func(cmds ...resCmd) error {
		in := cardinal.TickInput{}
		for i, cmd := range cmds {
			in.Inputs = append(in.Inputs, cardinal.Input{Sender: alice, Seq: uint64(i), Body: cmd})
		}

		_, tickErr := shard.Tick(in)

		return tickErr
	}

	sum := func() int32 {
		out, _ := cardinal.GetSingleton[resSum](shard)
		return out.Sum
	}

	for range 3 {
		require.NoError(t, tick())
	}

	assert.Equal(t, 1, index.builds, "built once and kept")
	assert.Zero(t, index.invalidated)
	assert.Equal(t, int32(10), sum())

	// The index is a cache: it does not see a row added behind its back until it is rebuilt. That
	// is the game's concern; what the shard owes is the invalidations below.
	_, err = shard.Spawn("world", hpComp{Current: 5})
	require.NoError(t, err)
	require.NoError(t, tick())
	assert.Equal(t, int32(10), sum())

	shard.InvalidateResources()
	assert.Equal(t, 1, index.invalidated)
	require.NoError(t, tick())
	assert.Equal(t, 2, index.builds)
	assert.Equal(t, int32(15), sum())

	// A tick that aborts: what the index saw of the tick is gone from the tables.
	require.ErrorIs(t, tick(resCmd{Panic: true}), cardinal.ErrTickAborted)
	assert.Equal(t, 2, index.invalidated)
	require.NoError(t, tick())
	assert.Equal(t, 3, index.builds)

	// Restore and Load replace the tables under it.
	checkpoint := shard.Checkpoint()
	require.NoError(t, shard.Restore(checkpoint))
	assert.Equal(t, 3, index.invalidated)

	var otherIndex *resIndex

	other, err := cardinal.NewShard(cardinal.ShardOptions{}, resModule(&otherIndex))
	require.NoError(t, err)
	require.NotSame(t, index, otherIndex, "each shard has its own instance")
	require.NoError(t, other.Load(shard.View()))
	assert.Equal(t, 1, otherIndex.invalidated)
	assert.Equal(t, 3, index.invalidated, "reading a shard's view does not disturb it")

	// A Load that fails leaves the shard, and so its resources, alone.
	require.Error(t, other.Load(tweakedSource{StateView: shard.View(), seq: 1 << 40, slot: func(
		_ int, slot cardinal.EntitySlot,
	) cardinal.EntitySlot {
		slot.Seq = 0
		return slot
	}}))
	assert.Equal(t, 1, otherIndex.invalidated)

	// A reset: the tables are emptied when the tick commits, and the Init systems refill them in
	// the next tick, before the first use.
	require.NoError(t, tick(resCmd{Reset: true}))
	assert.Equal(t, 4, index.invalidated)
	require.NoError(t, tick())
	assert.Equal(t, int32(10), sum(), "rebuilt from what the Init system spawned")

	// A resource is not state: a shard that invalidated more often has the same digest.
	require.NoError(t, other.Load(shard.View()))

	builds, otherBuilds := index.builds, otherIndex.builds

	for range 3 {
		other.InvalidateResources()
		require.NoError(t, tick())

		_, err = other.Tick(cardinal.TickInput{})
		require.NoError(t, err)
	}

	assert.Equal(t, shard.Digest(), other.Digest())
	assert.Equal(t, builds, index.builds)
	assert.Equal(t, otherBuilds+3, otherIndex.builds)
}

// lazyCmd spawns a row of Add hit points when Add is set. It adds Bump to the first row, through
// the pointer the system took before its commands or, when ViaSet is set, through Set. It counts
// itself in the singleton when Tally is set, and takes the first row through Mut without writing
// it when Touch is set. Then it uses the index when Use is set, which builds it if it is not
// built. When PutBack is set it then takes back its Bump and its Tally. It is rejected when Reject
// is set.
type lazyCmd struct {
	Add, Bump            int32
	ViaSet, Tally, Touch bool
	Use, PutBack, Reject bool
}

// lazyUser builds the index only when something uses it: a command, or the system itself before
// it handles any when early is set. When hold is set it takes the first row through Mut before its
// commands, and keeps the pointer.
type lazyUser struct {
	HP    cardinal.Write[hpComp]
	World cardinal.Entities
	Index cardinal.Res[*resIndex]
	Count cardinal.WriteSingleton[counterSingleton]
	Cmds  cardinal.Cmds[lazyCmd]
	early bool
	hold  bool
}

func (s lazyUser) use() {
	index := s.Index.Get()
	if index.built {
		return
	}

	index.sum = 0
	for _, hp := range s.HP.All() {
		index.sum += hp.Current
	}

	index.built = true
	index.builds++
}

func (s lazyUser) Run(cardinal.Tick) {
	if s.early {
		s.use()
	}

	var (
		first cardinal.Entity
		held  *hpComp
	)

	for e := range s.HP.All() {
		first = e
		break
	}

	if s.hold {
		held = s.HP.Mut(first)
	}

	s.Cmds.Each(func(c cardinal.Cmd[lazyCmd]) error {
		bump := func(by int32) {
			if c.Body.ViaSet {
				hp, _ := s.HP.Get(first)
				hp.Current += by
				s.HP.Set(first, hp)
			} else {
				held.Current += by
			}
		}

		if c.Body.Add != 0 {
			s.HP.Set(s.World.Spawn("world"), hpComp{Current: c.Body.Add, Max: c.Body.Add})
		}

		if c.Body.Bump != 0 {
			bump(c.Body.Bump)
		}

		if c.Body.Tally {
			s.Count.Mut().Value++
		}

		if c.Body.Touch {
			s.HP.Mut(first)
		}

		if c.Body.Use {
			s.use()
		}

		if c.Body.PutBack {
			if c.Body.Bump != 0 {
				bump(-c.Body.Bump)
			}

			if c.Body.Tally {
				s.Count.Mut().Value--
			}
		}

		if c.Body.Reject {
			return cardinal.Reject("no")
		}

		return nil
	})
}

// TestResourceFirstBuiltInRejectedCommandIsInvalidated: a resource built inside a command was
// built from tables that hold the command's writes. When the command is rejected the shard undoes
// the writes and invalidates the resource with them, so the next use builds it from the tables
// as they are. It does so whatever the command wrote: nothing, a write it put back, or a write
// through a pointer the system took before the command, which the shard cannot see. A resource
// that was built before the command started is kept, rejected or not.
func TestResourceFirstBuiltInRejectedCommandIsInvalidated(t *testing.T) {
	t.Parallel()

	alice := cardinal.PlayerIdentity("alice")

	newShard := func(t *testing.T, user lazyUser) (*cardinal.Shard, *resIndex) {
		t.Helper()

		var index *resIndex

		shard, err := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("res",
			cardinal.Component[hpComp](),
			cardinal.Singleton[counterSingleton](),
			cardinal.Command[lazyCmd](),
			cardinal.Resource(func() *resIndex {
				index = &resIndex{}
				return index
			}),
			cardinal.Init[resSeed](),
			cardinal.System(user),
		))
		require.NoError(t, err)

		// The seed's row of 10, and nothing built yet.
		_, err = shard.Tick(cardinal.TickInput{})
		require.NoError(t, err)

		return shard, index
	}

	tick := func(t *testing.T, shard *cardinal.Shard, cmds ...lazyCmd) {
		t.Helper()

		in := cardinal.TickInput{}
		for i, cmd := range cmds {
			in.Inputs = append(in.Inputs, cardinal.Input{Sender: alice, Seq: uint64(i), Body: cmd})
		}

		_, err := shard.Tick(in)
		require.NoError(t, err)
	}

	t.Run("built in a rejected command", func(t *testing.T) {
		t.Parallel()

		shard, index := newShard(t, lazyUser{})

		tick(t, shard, lazyCmd{Add: 5, Use: true, Reject: true})
		assert.Equal(t, 1, index.builds)
		assert.Equal(t, 1, index.invalidated, "invalidated with the command")
		assert.False(t, index.built)

		// The next use builds it from the tables without the rejected row.
		tick(t, shard, lazyCmd{Use: true})
		assert.Equal(t, 2, index.builds)
		assert.Equal(t, int32(10), index.sum)
	})

	t.Run("built in rejected commands that wrote nothing", func(t *testing.T) {
		t.Parallel()

		shard, index := newShard(t, lazyUser{})

		tick(t, shard,
			lazyCmd{Use: true, Reject: true}, lazyCmd{Use: true, Reject: true}, lazyCmd{Use: true, Reject: true})
		assert.Equal(t, 3, index.builds, "each rejected command builds the resource again")
		assert.Equal(t, 3, index.invalidated, "a rejected command kept a resource it built")
		assert.False(t, index.built)
	})

	t.Run("built after a write through a pointer held from before the command", func(t *testing.T) {
		t.Parallel()

		shard, index := newShard(t, lazyUser{hold: true})

		tick(t, shard, lazyCmd{Bump: 5, Use: true, Reject: true})
		assert.Equal(t, 1, index.builds)
		assert.Equal(t, 1, index.invalidated, "invalidated with the command")

		tick(t, shard, lazyCmd{Use: true})
		assert.Equal(t, 2, index.builds)
		assert.Equal(t, int32(10), index.sum)
	})

	// Each of these commands leaves the tables as it found them, so a rollback has nothing to undo.
	// The index was built while they held the write.
	for _, put := range []struct {
		name string
		user lazyUser
		cmd  lazyCmd
	}{
		{"a write through a held pointer", lazyUser{hold: true}, lazyCmd{Bump: 5}},
		{"a Set of a held row", lazyUser{hold: true}, lazyCmd{Bump: 5, ViaSet: true}},
		{"a singleton write", lazyUser{}, lazyCmd{Tally: true}},
	} {
		t.Run("built after "+put.name+" that the command put back", func(t *testing.T) {
			t.Parallel()

			shard, index := newShard(t, put.user)

			cmd := put.cmd
			cmd.Use, cmd.PutBack, cmd.Reject = true, true, true
			tick(t, shard, cmd)
			assert.Equal(t, 1, index.builds)
			assert.Equal(t, 1, index.invalidated, "kept an index built from a write")

			tick(t, shard, lazyCmd{Use: true})
			assert.Equal(t, 2, index.builds)
			assert.Equal(t, int32(10), index.sum)
		})
	}

	t.Run("built after a singleton write", func(t *testing.T) {
		t.Parallel()

		shard, index := newShard(t, lazyUser{})

		tick(t, shard, lazyCmd{Tally: true, Use: true, Reject: true})
		assert.Equal(t, 1, index.builds)
		assert.Equal(t, 1, index.invalidated, "invalidated with the command")
	})

	t.Run("built after a Mut that wrote nothing", func(t *testing.T) {
		t.Parallel()

		shard, index := newShard(t, lazyUser{})

		tick(t, shard, lazyCmd{Touch: true, Use: true, Reject: true})
		assert.Equal(t, 1, index.invalidated)
	})

	t.Run("built while the system holds a pointer", func(t *testing.T) {
		t.Parallel()

		shard, index := newShard(t, lazyUser{hold: true})

		tick(t, shard, lazyCmd{Use: true, Reject: true})
		assert.Equal(t, 1, index.invalidated)
	})

	t.Run("built in an accepted command", func(t *testing.T) {
		t.Parallel()

		shard, index := newShard(t, lazyUser{})

		tick(t, shard, lazyCmd{Add: 5, Use: true}, lazyCmd{Add: 1, Use: true, Reject: true})
		assert.Equal(t, 1, index.builds)
		assert.Zero(t, index.invalidated, "a later rejection does not undo an accepted build")
		assert.Equal(t, int32(15), index.sum)
	})

	t.Run("built before the command", func(t *testing.T) {
		t.Parallel()

		shard, index := newShard(t, lazyUser{early: true})

		tick(t, shard, lazyCmd{Add: 5, Use: true, Reject: true})
		assert.Equal(t, 1, index.builds)
		assert.Zero(t, index.invalidated, "a rejection does not drop what it did not build")
		assert.Equal(t, int32(10), index.sum)
	})
}

type resNil struct{}

func (*resNil) Invalidate() {}

func (*resNil) Built() bool { return false }

func TestDerivedResourceRegistration(t *testing.T) {
	t.Parallel()

	var index *resIndex

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, resModule(&index))
	require.NoError(t, err)

	// A resource is not in the schema, and both of its users are in the schedule under its name.
	for _, entry := range shard.Schema() {
		assert.NotContains(t, entry.Name, "resIndex")
	}

	schedule := shard.Schedule()
	require.Len(t, schedule, 2)
	assert.Equal(t, []string{"res.resIndex"}, schedule[0].Resources)
	assert.Equal(t, []string{"res.resIndex"}, schedule[1].Resources)
	assert.NotEqual(t, schedule[0].Wave, schedule[1].Wave, "two users of one resource cannot run side by side")
	assert.Equal(t, []string{"res.resIndex"}, shard.InitSchedule()[0].Resources)

	build := func(parts ...cardinal.Part) error {
		_, buildErr := cardinal.NewShard(cardinal.ShardOptions{}, cardinal.Module("res", parts...))
		return buildErr
	}

	newIndex := func() *resIndex { return &resIndex{} }

	require.ErrorIs(t, build(cardinal.Resource[*resIndex](nil)), cardinal.ErrInvalidType)
	require.ErrorIs(t, build(cardinal.Resource(func() *resNil { return nil })), cardinal.ErrInvalidType)
	require.ErrorIs(t, build(cardinal.Resource(newIndex), cardinal.Resource(newIndex)), cardinal.ErrDuplicateType)
	require.ErrorIs(t, build(cardinal.System[resPeer]()), cardinal.ErrUndeclaredType)
}

// logRecorder is a [slog.Handler] that keeps what it is given.
type logRecorder struct {
	min     slog.Level
	records []slog.Record
}

func (h *logRecorder) Enabled(_ context.Context, level slog.Level) bool { return level >= h.min }

func (h *logRecorder) Handle(_ context.Context, record slog.Record) error {
	h.records = append(h.records, record)
	return nil
}

func (h *logRecorder) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *logRecorder) WithGroup(string) slog.Handler      { return h }

type logSystem struct {
	Log  cardinal.Log
	Seen cardinal.WriteSingleton[counterSingleton]
}

func (s logSystem) Run(tick cardinal.Tick) {
	s.Seen.Mut().Value++

	s.Log.Debug("too quiet to hear")
	s.Log.Info("ticked", slog.Int("n", s.Seen.Mut().Value), slog.String("who", "me"))

	if tick.Number%2 == 0 {
		s.Log.Warn("even")
		s.Log.Error("very even")
	}
}

func logModule() cardinal.ModuleDef {
	return cardinal.Module("log", cardinal.Singleton[counterSingleton](), cardinal.System[logSystem]())
}

// TestLogHandle: a system's log records reach the host's handler with the system's name and the
// tick number, and no time. A replaying shard, and one without a handler, logs nothing, and what a
// system logs never shows in state.
func TestLogHandle(t *testing.T) {
	t.Parallel()

	recorder := &logRecorder{min: slog.LevelInfo}

	shard, err := cardinal.NewShard(cardinal.ShardOptions{Log: recorder}, logModule())
	require.NoError(t, err)

	quiet, err := cardinal.NewShard(cardinal.ShardOptions{}, logModule())
	require.NoError(t, err)

	tickBoth := func() {
		for _, s := range []*cardinal.Shard{shard, quiet} {
			_, tickErr := s.Tick(cardinal.TickInput{})
			require.NoError(t, tickErr)
		}
	}

	tickBoth()
	require.Len(t, recorder.records, 1, "Debug is below the handler's level")

	record := recorder.records[0]
	assert.Equal(t, "ticked", record.Message)
	assert.Equal(t, slog.LevelInfo, record.Level)
	assert.True(t, record.Time.IsZero(), "a system has no wall clock")

	var attrs []string

	record.Attrs(func(a slog.Attr) bool {
		attrs = append(attrs, a.String())
		return true
	})

	assert.Equal(t, []string{"system=log.logSystem", "tick=1", "n=1", "who=me"}, attrs)

	tickBoth()
	require.Len(t, recorder.records, 4)
	assert.Equal(t, slog.LevelWarn, recorder.records[2].Level)
	assert.Equal(t, slog.LevelError, recorder.records[3].Level)

	// Replaying: the ticks run, and say nothing.
	shard.SetReplaying(true)
	assert.True(t, shard.Replaying())

	tickBoth()
	tickBoth()
	assert.Len(t, recorder.records, 4)

	shard.SetReplaying(false)
	tickBoth()
	assert.Len(t, recorder.records, 5)

	assert.Equal(t, quiet.Digest(), shard.Digest(), "logging is not state")
}

// TestDiscardedLogDoesNotAllocate: with no handler, a log call costs a nil check.
func TestDiscardedLogDoesNotAllocate(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector changes what escapes to the heap")
	}

	shard, err := cardinal.NewShard(cardinal.ShardOptions{}, logModule())
	require.NoError(t, err)

	tick := func() {
		if _, tickErr := shard.Tick(cardinal.TickInput{}); tickErr != nil {
			t.Fatal(tickErr)
		}
	}

	tick()
	require.Zero(t, testing.AllocsPerRun(100, tick))

	// A replaying shard with a handler is as cheap.
	loud, err := cardinal.NewShard(cardinal.ShardOptions{Log: &logRecorder{}}, logModule())
	require.NoError(t, err)

	loud.SetReplaying(true)

	tickLoud := func() {
		if _, tickErr := loud.Tick(cardinal.TickInput{}); tickErr != nil {
			t.Fatal(tickErr)
		}
	}

	tickLoud()
	require.Zero(t, testing.AllocsPerRun(100, tickLoud))
}
