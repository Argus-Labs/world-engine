package snapshot_test

import (
	"errors"
	"testing"

	"github.com/argus-labs/world-engine/world/snapshot"
)

func TestHaltBreaker(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if _, ok, err := snapshot.CheckHalt(dir, 10, 0); ok || err != nil {
		t.Fatalf("no record: %v, %v", ok, err)
	}

	halt := snapshot.HaltRecord{
		SnapshotTick: 10,
		FatalTick:    12,
		CommandSeqs:  []snapshot.CommandSeq{{Identity: "p:alice", Space: 1, Seq: 7}},
		LinkMsgIDs:   []string{"nats-42"},
		Phase:        "combat",
		Panic:        "index out of range",
	}

	for want := 1; want <= 3; want++ {
		rec, err := snapshot.RecordHalt(dir, halt)
		if err != nil {
			t.Fatal(err)
		}

		if rec.HaltCount != want {
			t.Fatalf("halt count = %d, want %d", rec.HaltCount, want)
		}

		got, ok, err := snapshot.CheckHalt(dir, 10, 0)

		switch {
		case want < snapshot.MaxHaltsPerSnapshot && (err != nil || !ok):
			t.Fatalf("halt %d: %v, %v", want, ok, err)
		case want >= snapshot.MaxHaltsPerSnapshot && !errors.Is(err, snapshot.ErrCrashLoop):
			t.Fatalf("halt %d: err = %v, want ErrCrashLoop", want, err)
		}

		if got.CommandSeqs[0].Seq != 7 || got.LinkMsgIDs[0] != "nats-42" || got.Phase != "combat" {
			t.Fatalf("record = %+v", got)
		}
	}

	// A record of another snapshot is stale.
	if _, ok, err := snapshot.CheckHalt(dir, 11, 0); ok || err != nil {
		t.Fatalf("stale record: %v, %v", ok, err)
	}

	// A halt from a later snapshot starts counting again.
	halt.SnapshotTick = 20

	rec, err := snapshot.RecordHalt(dir, halt)
	if err != nil || rec.HaltCount != 1 {
		t.Fatalf("new snapshot: %d, %v", rec.HaltCount, err)
	}
}

// TestWriterClearsHaltOnLaterSnapshot checks that a halt record survives a snapshot of the tick
// it names, which a restart may write before anything runs, and is cleared by a later one.
func TestWriterClearsHaltOnLaterSnapshot(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	if _, err := snapshot.RecordHalt(dir, snapshot.HaltRecord{SnapshotTick: 10, FatalTick: 11}); err != nil {
		t.Fatal(err)
	}

	w, err := snapshot.NewWriter(snapshot.WriterOptions{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}

	w.Submit(10, fake(10))

	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}

	if _, ok, _ := snapshot.ReadHalt(dir); !ok {
		t.Fatal("the halt record was cleared by a snapshot of the same tick")
	}

	w.Submit(11, fake(11))

	if err := w.Close(); err != nil {
		t.Fatal(err)
	}

	if _, ok, _ := snapshot.ReadHalt(dir); ok {
		t.Fatal("the halt record survived a later snapshot")
	}
}
