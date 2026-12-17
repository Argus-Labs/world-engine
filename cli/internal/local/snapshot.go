package local

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/nats-io/nats.go/jetstream"
)

const snapshotBucketSuffix = "_snapshot"

// snapshotBucket is the object store a shard instance snapshots into.
func snapshotBucket(project, instanceID string) string {
	return fmt.Sprintf("%s_%s%s", project, instanceID, snapshotBucketSuffix)
}

// purgeSnapshot deletes a legacy JetStream bucket if present. A shard of the first Cardinal
// (world-engine up to v0.18) snapshots into the bucket "<project>_<instance>_snapshot", named
// by that release's pkg/cardinal/snapshot/storage_jetstream.go. A shard on the World host
// keeps a journal on disk instead and has no bucket. Callers stop the shard before wiping.
func purgeSnapshot(ctx context.Context, natsURL, project, instanceID string) error {
	if project == "" || instanceID == "" {
		return errors.New("PurgeShard: project and instanceID are required")
	}

	js, done, err := connectJetStream(ctx, natsURL)
	if err != nil {
		return err
	}
	defer done()

	bucket := snapshotBucket(project, instanceID)
	if err := js.DeleteObjectStore(ctx, bucket); err != nil && !errors.Is(err, jetstream.ErrBucketNotFound) {
		return fmt.Errorf("delete snapshot bucket %s: %w", bucket, err)
	}

	return nil
}

func connectJetStream(ctx context.Context, natsURL string) (jetstream.JetStream, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}

	var opts []nats.Option

	if deadline, ok := ctx.Deadline(); ok {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return nil, nil, context.DeadlineExceeded
		}

		if remaining < nats.DefaultTimeout {
			opts = append(opts, nats.Timeout(remaining))
		}
	}

	nc, err := nats.Connect(natsURL, opts...)
	if err != nil {
		return nil, nil, fmt.Errorf("connect to NATS at %s: %w", natsURL, err)
	}

	js, err := jetstream.New(nc)
	if err != nil {
		nc.Close()
		return nil, nil, fmt.Errorf("create jetstream context: %w", err)
	}

	return js, nc.Close, nil
}
