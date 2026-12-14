package micro

import (
	"errors"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// NATS invokes ErrHandler with a nil subscription for connection-level async
// errors, so this test guards against regressing to a nil-pointer panic.
func TestClient_HandleErrorWithNilSubscription(t *testing.T) {
	t.Parallel()

	client := &Client{log: zerolog.Nop()}

	assert.NotPanics(t, func() {
		client.handleError(nil, nil, errors.New("transient connection error"))
	})
}

func TestNATSConfig_Validate(t *testing.T) {
	t.Parallel()

	require.NoError(t, NATSConfig{URL: "nats://127.0.0.1:4222"}.Validate())
	require.ErrorContains(t, NATSConfig{}.Validate(), "NATS URL is required")
}

func TestClient_Close(t *testing.T) {
	t.Parallel()

	t.Run("nil connection does not panic", func(t *testing.T) {
		t.Parallel()

		client := &Client{log: zerolog.Nop()}
		assert.NotPanics(t, client.Close)
	})

	t.Run("closes underlying connection", func(t *testing.T) {
		t.Parallel()

		client := NewTestClient(t)
		require.True(t, client.IsConnected())

		client.Close()
		assert.True(t, client.IsClosed())
	})
}
