package intershard_test

import (
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/nats-io/nats.go/jetstream"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Stream updates and durable consumer creation can overlap when links open the same inbox.
// NATS v2.15.0 raced on fileStore.cfg.Name; keep exercising both public operations under -race.
func TestConcurrentStreamUpdateAndConsumerCreate(t *testing.T) {
	t.Parallel()

	js := startBroker(t).admin(t)

	ctx, cancel := context.WithTimeout(t.Context(), waitLimit)
	defer cancel()

	config := jetstream.StreamConfig{Name: "QA", Subjects: []string{"qa.>"}, Storage: jetstream.FileStorage}
	_, err := js.CreateStream(ctx, config)
	require.NoError(t, err)

	start := make(chan struct{})

	var wg sync.WaitGroup
	wg.Go(func() {
		<-start

		for i := range 300 {
			config.MaxMsgs = int64(1000 + i%2)
			if _, err := js.UpdateStream(ctx, config); !assert.NoError(t, err) {
				return
			}
		}
	})
	wg.Go(func() {
		<-start

		for i := range 300 {
			name := fmt.Sprintf("qa%d", i)

			_, err := js.CreateConsumer(ctx, "QA", jetstream.ConsumerConfig{
				Durable: name, AckPolicy: jetstream.AckExplicitPolicy,
			})
			if !assert.NoError(t, err) {
				return
			}

			if !assert.NoError(t, js.DeleteConsumer(ctx, "QA", name)) {
				return
			}
		}
	})
	close(start)
	wg.Wait()

	stream, err := js.Stream(ctx, "QA")
	require.NoError(t, err)
	info, err := stream.Info(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1001), info.Config.MaxMsgs)
	require.Zero(t, info.State.Consumers)
}
