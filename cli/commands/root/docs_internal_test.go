package root

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/rotisserie/eris"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	errorspkg "github.com/argus-labs/world-engine/cli/internal/errors"
)

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

type notifyWriter struct{ written chan struct{} }

func (w notifyWriter) Write(p []byte) (int, error) {
	select {
	case w.written <- struct{}{}:
	default:
	}

	return len(p), nil
}

func TestConfirmPrompt(t *testing.T) {
	t.Parallel()

	prompt := "Open " + docsURL + " in your browser?"
	wantPrompt := "Open https://world.dev in your browser? (y/n): "
	reprompt := wantPrompt + "Must be \"y\" or \"n\"\n" + wantPrompt

	tests := []struct {
		name       string
		input      string
		want       bool
		wantOutput string
	}{
		{"yes short", "y\n", true, wantPrompt},
		{"yes full", "yes\n", true, wantPrompt},
		{"yes no newline", "y", true, wantPrompt},
		{"yes mixed case", "YeS\n", true, wantPrompt},
		{"yes uppercase", "Y\n", true, wantPrompt},
		{"empty defaults to yes", "\n", true, wantPrompt},
		{"empty crlf defaults to yes", "\r\n", true, wantPrompt},
		{"no short", "n\n", false, wantPrompt},
		{"no full", "no\n", false, wantPrompt},
		{"no mixed case", "No\n", false, wantPrompt},
		{"no uppercase", "N\n", false, wantPrompt},
		{"eof declines", "", false, wantPrompt + "\n"},
		{"invalid reprompts", "maybe\nn\n", false, reprompt},
		{"padded reprompts", " y \ny\n", true, reprompt},
		{"spaces reprompt", "   \nn\n", false, reprompt},
		{"invalid then eof declines", "maybe\n", false, reprompt + "\n"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			got, err := confirmPrompt(t.Context(), strings.NewReader(tc.input), &out, prompt)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.wantOutput, out.String())
		})
	}
}

func TestConfirmPrompt_ContextCanceled(t *testing.T) {
	t.Parallel()

	t.Run("before read", func(t *testing.T) {
		t.Parallel()

		pr, pw := io.Pipe()

		t.Cleanup(func() { _ = pr.Close(); _ = pw.Close() })

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		var out bytes.Buffer

		confirmed, err := confirmPrompt(ctx, pr, &out, "Open "+docsURL+" in your browser?")
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, confirmed)
		assert.Empty(t, out.String())
		assert.False(t, errorspkg.ShouldPrint(eris.Wrap(err, "failed to confirm")))
	})

	t.Run("unblocks blocked read", func(t *testing.T) {
		t.Parallel()

		pr, pw := io.Pipe()

		t.Cleanup(func() { _ = pw.Close(); _ = pr.Close() })

		ctx, cancel := context.WithCancel(t.Context())
		written := make(chan struct{}, 1)
		done := make(chan error, 1)

		go func() {
			_, err := confirmPrompt(ctx, pr, notifyWriter{written: written}, "Open "+docsURL+" in your browser?")
			done <- err
		}()

		<-written
		cancel()

		err := <-done
		require.ErrorIs(t, err, context.Canceled)
		assert.False(t, errorspkg.ShouldPrint(eris.Wrap(err, "failed to confirm")))
	})
}

func TestConfirmPrompt_ReadError(t *testing.T) {
	t.Parallel()

	readErr := errors.New("boom")

	var out bytes.Buffer

	confirmed, err := confirmPrompt(t.Context(), errReader{err: readErr}, &out, "Open "+docsURL+" in your browser?")
	require.ErrorIs(t, err, readErr)
	assert.False(t, confirmed)
	assert.True(t, errorspkg.ShouldPrint(eris.Wrap(err, "failed to confirm")))
}
