package logtail

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/charmbracelet/bubbles/key"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/x/ansi"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/cli/internal/status"
)

func mustQuit(t *testing.T, cmd tea.Cmd) {
	t.Helper()
	require.NotNil(t, cmd, "expected a quit Cmd")
	_, ok := cmd().(tea.QuitMsg)
	require.True(t, ok, "expected cmd to resolve to tea.QuitMsg")
}

func TestTailModel_Enter_Quits(t *testing.T) {
	t.Parallel()

	m := newModel(t.Context(), true, nil)
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	mustQuit(t, cmd)
}

func TestTailModel_CtrlC_QuitsAndMarksCanceled(t *testing.T) {
	t.Parallel()

	m := newModel(t.Context(), true, nil)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyCtrlC})
	mustQuit(t, cmd)

	out, ok := next.(*model)
	require.True(t, ok)
	require.True(t, out.canceled)
}

func TestTailModel_ReloadKey_WhenEnabled_QuitsAndMarksReload(t *testing.T) {
	t.Parallel()

	m := newModel(t.Context(), true, nil)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(DefaultReloadKeys().Reload.Keys()[0])})
	mustQuit(t, cmd)

	out, ok := next.(*model)
	require.True(t, ok)
	require.True(t, out.reload)
	require.False(t, out.canceled)
}

func TestTailModel_ReloadKey_WhenDisabled_IsIgnored(t *testing.T) {
	t.Parallel()

	m := newModel(t.Context(), false, nil)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(DefaultReloadKeys().Reload.Keys()[0])})
	require.Nil(t, cmd, "reload hotkey must be a no-op when onReload is nil")

	out, ok := next.(*model)
	require.True(t, ok)
	require.False(t, out.reload)
}

func TestTailModel_UnknownKey_IsIgnored(t *testing.T) {
	t.Parallel()

	m := newModel(t.Context(), true, nil)
	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("x")})
	require.Nil(t, cmd)

	out, ok := next.(*model)
	require.True(t, ok)
	require.False(t, out.reload)
	require.False(t, out.canceled)
}

func TestTailModel_CtxDone_QuitsRegardlessOfMessage(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	m := newModel(ctx, true, nil)
	_, cmd := m.Update(logLineMsg{Line: "irrelevant"})
	mustQuit(t, cmd)
}

func TestTailModel_LogLine_ReturnsNonNilCmd(t *testing.T) {
	t.Parallel()

	m := newModel(t.Context(), true, nil)
	_, cmd := m.Update(logLineMsg(status.LogLine{InstanceName: "gameplay-2", Line: "hello"}))
	require.NotNil(t, cmd, "a log line must schedule a print")
}

func TestTailModel_StreamEnded_ReturnsNonNilCmd(t *testing.T) {
	t.Parallel()

	m := newModel(t.Context(), true, nil)
	_, cmd := m.Update(streamEndedMsg{})
	require.NotNil(t, cmd, "stream end must schedule the closing banner")
}

func TestDefaultReloadKeys_CarryKeysAndHelp(t *testing.T) {
	t.Parallel()

	keys := DefaultReloadKeys()

	assert.Equal(t, []string{"r"}, keys.Reload.Keys())
	assert.Equal(t, "reload", keys.Reload.Help().Desc)
	assert.Equal(t, []string{"ctrl+r"}, keys.PurgeReload.Keys())
	assert.Equal(t, "purge & reload", keys.PurgeReload.Help().Desc)
}

func TestReloadKeys_SetEnabled(t *testing.T) {
	t.Parallel()

	keys := DefaultReloadKeys().WithEnabled(false)

	assert.False(t, keys.Reload.Enabled())
	assert.False(t, keys.PurgeReload.Enabled())
}

func TestTailModel_HelpKey_TogglesWithoutQuitting(t *testing.T) {
	t.Parallel()

	m := newModel(t.Context(), true, stubExtras())
	require.Contains(t, plain(m.View()), "? more")

	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("?")})
	require.Nil(t, cmd, "help must not quit the tail view")

	out, ok := next.(*model)
	require.True(t, ok)
	assert.Contains(t, plain(out.View()), "? less")
	assert.False(t, out.reload)
}

func stubExtras() []ExtraAction {
	action := func(digit, label string) ExtraAction {
		return ExtraAction{
			Binding: key.NewBinding(key.WithKeys(digit), key.WithHelp(digit, label)),
			Run:     func(context.Context) (string, error) { return label + "ed", nil },
		}
	}

	return []ExtraAction{
		action("1", "resum"), action("2", "paus"), action("3", "step"), action("4", "reset"),
	}
}

func TestTailModel_DebugKey_RunsWithoutQuitting(t *testing.T) {
	t.Parallel()

	m := newModel(t.Context(), true, stubExtras())

	next, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("2")})
	require.NotNil(t, cmd, "pause must produce a command")

	out, ok := next.(*model)
	require.True(t, ok)
	assert.False(t, out.reload)
	assert.False(t, out.canceled)

	msg, ok := cmd().(actionResultMsg)
	require.True(t, ok)
	require.NoError(t, msg.err)
	assert.Equal(t, "paused", msg.text)
}

func TestTailModel_DebugKeys_DisabledWithoutHooks(t *testing.T) {
	t.Parallel()

	m := newModel(t.Context(), true, nil)

	for _, digit := range []string{"1", "2", "3", "4"} {
		_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(digit)})
		assert.Nil(t, cmd, digit)
	}
}

func TestTailModel_DebugResult_PrintsError(t *testing.T) {
	t.Parallel()

	m := newModel(t.Context(), true, stubExtras())

	next, cmd := m.Update(actionResultMsg{err: errors.New("world is not paused")})
	assert.NotNil(t, cmd)

	out, ok := next.(*model)
	require.True(t, ok)
	assert.False(t, out.canceled)
}

func TestTailModel_HelpLines(t *testing.T) {
	t.Parallel()

	m := newModel(t.Context(), true, stubExtras())

	short := plain(m.legend.View(m.primaryBindings(), secondaryBindings(m.extras)))
	assert.Contains(t, short, "enter menu")
	assert.Contains(t, short, "r reload")
	assert.Contains(t, short, "ctrl+r purge & reload")
	assert.Contains(t, short, "? more")
	assert.NotContains(t, short, "quit", "ctrl+c is a terminal convention, not ours to teach")
	assert.NotContains(t, short, "resume")

	require.True(t, m.legend.HandleToggle(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("?")}, true))
	full := plain(m.legend.View(m.primaryBindings(), secondaryBindings(m.extras)))
	assert.Contains(t, full, "1 resum")
	assert.Contains(t, full, "2 paus")
	assert.Contains(t, full, "3 step")
	assert.Contains(t, full, "4 reset")
	assert.Contains(t, full, "? less")
}

func plain(s string) string { return ansi.Strip(s) }

func TestRun_ReturnsPromptlyOnCancelAfterStreamEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	ended := make(chan struct{})
	done := make(chan error, 1)

	go func() {
		done <- Run(ctx, func(_ context.Context, out chan<- status.LogLine) error {
			close(out)
			close(ended)

			return nil
		}, nil, nil)
	}()

	<-ended
	// Let Bubble Tea process streamEndedMsg before canceling so no further tea.Msg arrives.
	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("logtail.Run deadlocked after context cancel following stream end")
	}
}

// TestRun_JoinsPumpBeforeReturning verifies that Run does not return (and therefore
// cannot start a reload stream) until pumpLogLines has drained linesCh and received
// the stream's terminal error from streamErrCh.
func TestRun_JoinsPumpBeforeReturning(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	streamStarted := make(chan struct{})
	sawCancel := make(chan struct{})
	releaseClose := make(chan struct{})
	outClosed := make(chan struct{})
	releaseReturn := make(chan struct{})

	done := make(chan error, 1)

	go func() {
		done <- Run(ctx, func(tailCtx context.Context, out chan<- status.LogLine) error {
			close(streamStarted)
			<-tailCtx.Done()
			close(sawCancel)

			<-releaseClose
			close(out)
			close(outClosed)

			<-releaseReturn

			return tailCtx.Err()
		}, nil, nil)
	}()

	<-streamStarted
	cancel()
	<-sawCancel

	// While linesCh is still open, pumpLogLines is still running, so Run must wait.
	select {
	case err := <-done:
		t.Fatalf("Run returned before stream closed linesCh (err=%v)", err)
	case <-time.After(60 * time.Millisecond):
	}

	close(releaseClose)
	<-outClosed

	// Even after linesCh closes, pumpLogLines still waits for streamErrCh.
	select {
	case err := <-done:
		t.Fatalf("Run returned before openStream exited (err=%v)", err)
	case <-time.After(60 * time.Millisecond):
	}

	close(releaseReturn)

	select {
	case err := <-done:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(2 * time.Second):
		t.Fatal("Run did not return after pump finished")
	}
}
