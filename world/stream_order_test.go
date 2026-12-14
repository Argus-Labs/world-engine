package world_test

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/world"
)

type rvEcho struct{ N int64 }

type rvEchoLog struct{ Seen world.List[int64] }

type rvEchoFirst struct {
	Out world.Send[rvEcho]
}

func (s rvEchoFirst) Run(world.Tick) { s.Out.Send(rvEcho{N: 1}) }

// rvEchoMiddle both receives and sends the same signal.
type rvEchoMiddle struct {
	In  world.Recv[rvEcho]
	Out world.Send[rvEcho]
	Log world.WriteSingleton[rvEchoLog]
}

func (s rvEchoMiddle) Run(world.Tick) {
	seen := 0

	for echo := range s.In.All() {
		s.Out.Send(rvEcho{N: echo.N * 10})
		s.Log.Mut().Seen.Append(echo.N)

		seen++
	}

	// Its own sends are not visible to it, during the loop or after it.
	if seen != 2 || s.In.Len() != 2 {
		panic("rv: a system saw its own sends")
	}
}

type rvEchoLastLog struct{ Seen world.List[int64] }

type rvEchoLast struct {
	In  world.Recv[rvEcho]
	Log world.WriteSingleton[rvEchoLastLog]
}

func (s rvEchoLast) Run(world.Tick) {
	var seen world.List[int64]
	for echo := range s.In.All() {
		seen.Append(echo.N)
	}

	s.Log.Set(rvEchoLastLog{Seen: seen})
}

// TestSystemThatSendsAndReceivesOneSignal: a system holding both ends of a signal sees
// what earlier systems and the host sent and never its own sends; later systems see the stream in
// schedule order and then send order, host inputs first. Holding both ends alone is refused: its
// sends would have no later reader.
func TestSystemThatSendsAndReceivesOneSignal(t *testing.T) {
	t.Parallel()

	s := rvShard(t, world.Module("rv",
		world.Signal[rvEcho](world.External),
		world.Singleton[rvEchoLog](),
		world.Singleton[rvEchoLastLog](),
		world.System(rvEchoFirst{}),
		world.System(rvEchoMiddle{}),
		world.System(rvEchoLast{}),
	))

	in := []world.Input{
		{Sender: world.HostIdentity, Seq: 1, Body: rvEcho{N: 7}},
		{Sender: "p:a", Seq: 2, Body: rvEcho{N: 8}}, // players may not inject it
	}

	for range 2 {
		res, err := s.Tick(in...)
		require.NoError(t, err)
		require.Equal(t, []world.ReplyCode{world.CodeOK, world.CodeForbidden}, rvCodes(res))

		last, _ := world.GetSingleton[rvEchoLastLog](s)
		assert.Equal(t, []int64{7, 1, 70, 10}, slices.Collect(last.Seen.Values()))
	}

	middle, _ := world.GetSingleton[rvEchoLog](s)
	assert.Equal(t, []int64{7, 1, 7, 1}, slices.Collect(middle.Seen.Values()), "signals do not cross ticks")

	_, err := world.New(world.Module("rv",
		world.Signal[rvEcho](world.External),
		world.Singleton[rvEchoLog](),
		world.System(rvEchoMiddle{}),
	))
	require.ErrorIs(t, err, world.ErrSignalNeverRead)
}

type rvSecondSender struct {
	Out world.Send[rvEcho]
}

func (s rvSecondSender) Run(world.Tick) { s.Out.Send(rvEcho{N: 2}) }

type rvFirstEmitter struct {
	Out world.Emit[rvSeen]
}

func (s rvFirstEmitter) Run(world.Tick) { s.Out.Send(rvSeen{N: 1}) }

type rvSecondEmitter struct {
	Out world.Emit[rvSeen]
}

func (s rvSecondEmitter) Run(world.Tick) { s.Out.Send(rvSeen{N: 2}) }

// TestWaveAnalysisIgnoresStreamOrder: ScheduledSystem.Wave is "an analysis of what
// could run side by side". Stream order is "schedule order, then send order", and events leave in
// emission order, so two systems that send one signal, or emit one event, cannot run side by side:
// the order of the stream would depend on who ran first. accessSet.conflicts (system.go) compares
// sends with recvs only and ignores emits, so it puts both pairs in one wave.
func TestWaveAnalysisIgnoresStreamOrder(t *testing.T) {
	t.Parallel()

	s := rvShard(t, world.Module("rv",
		world.Signal[rvEcho](),
		world.Event[rvSeen](),
		world.Singleton[rvEchoLastLog](),
		world.System(rvEchoFirst{}),
		world.System(rvSecondSender{}),
		world.System(rvFirstEmitter{}),
		world.System(rvSecondEmitter{}),
		world.System(rvEchoLast{}),
	))

	waves := map[string]int{}
	for _, sys := range s.Schedule() {
		waves[sys.Name] = sys.Wave
	}

	require.Len(t, waves, 5)
	assert.NotEqual(t, waves["rv.rvEchoFirst"], waves["rv.rvSecondSender"],
		"two systems that send the same signal are in one wave")
	assert.NotEqual(t, waves["rv.rvFirstEmitter"], waves["rv.rvSecondEmitter"],
		"two systems that emit the same event are in one wave")
}

type rvOrphan struct{ N int }

// TestExternalSignalWithNoReaderIsAccepted records current behaviour the review lists
// as an observation, not a defect: the startup checks look at Send and Recv handles only, so an
// External signal that no system receives passes New, and a host input of it is replied to
// with "ok" and dropped.
func TestExternalSignalWithNoReaderIsAccepted(t *testing.T) {
	t.Parallel()

	s, err := world.New(world.Module("rv", world.Signal[rvOrphan](world.External)))
	require.NoError(t, err)

	res, err := s.Tick(world.Input{Sender: world.HostIdentity, Seq: 1, Body: rvOrphan{N: 1}})
	require.NoError(t, err)
	assert.Equal(t, []world.ReplyCode{world.CodeOK}, rvCodes(res))
}
