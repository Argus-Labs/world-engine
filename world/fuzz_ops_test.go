package world_test

import (
	"math"
	"slices"
	"strconv"

	"github.com/argus-labs/world-engine/world"
)

// fzA is a plain-data component.
type fzA struct{ V int64 }

// fzB is a component that holds a string, a List and a float.
type fzB struct {
	Name  string
	Items world.List[int32]
	F     float64
}

// fzState is a singleton the fuzz systems write. It belongs to the run: a reset zeroes it.
type fzState struct {
	N   int64
	Log world.List[int64]
}

// fzSigLog is a singleton the sink system overwrites with the signals it received this tick.
type fzSigLog struct {
	Seen world.List[int64]
}

// fzKeep is a PerWorld singleton: a reset leaves it alone. Inits counts the runs of the Init
// system, the one at genesis included.
type fzKeep struct {
	N     int64
	Inits int64
}

// fzJob is the item of the run's queue, fzShardJob of the PerWorld one.
type fzJob struct{ V int64 }

type fzShardJob struct{ V int64 }

type fzSig struct{ V int64 }

type fzEv struct {
	V int64
	E world.Entity
}

// fzMail and fzParcel are the messages of the two outboxes. A parcel holds a string and a List, so
// an outbox entry is not always plain bytes.
type fzMail struct{ V int64 }

type fzParcel struct {
	V     int64
	Label string
	Items world.List[int32]
}

// parcelValue derives a parcel from one number.
func parcelValue(v int64) fzParcel {
	p := fzParcel{V: v, Label: "p" + strconv.FormatInt(v%3, 10)}

	for i := range v & 3 {
		p.Items.Append(int32(v - i))
	}

	return p
}

// sameParcel reports whether p is the parcel parcelValue derives from v.
func sameParcel(p fzParcel, v int64) bool {
	want := parcelValue(v)

	return p.V == want.V && p.Label == want.Label &&
		slices.Equal(slices.Collect(p.Items.Values()), slices.Collect(want.Items.Values()))
}

// Operation kinds. The expect kinds read state inside the tick and panic on a mismatch, so they
// check what a system sees mid-tick, not only what is left afterwards.
const (
	opSpawn uint8 = iota
	opDestroy
	opSetA
	opSetB
	opMutB
	opTakeA
	opWriteA
	opDeleteA
	opDeleteB
	opSignal
	opEmit
	opStateSet
	opStateTake
	opStateWrite
	opUrgentA
	opPanic
	opSpawnChild
	opPush
	opDrain
	opReset
	opKeepSet
	opFloatB
	opPost
	// The Update kinds come last, so the kinds above keep their values and the fuzz corpus, which
	// fzKinds decodes, means what it meant before they existed.
	opUpdateA      // Update fzA: set V
	opUpdateB      // Update fzB: what opMutB does, through a pointer that dies with the callback
	opUpdateNested // Update fzA, and inside it Update fzB and fzA of the same entity again
)

const (
	opExpectA uint8 = iota + 100
	opExpectB
	opExpectAlive
	opExpectLen
	opExpectOrder
	opExpectFamily
	opExpectOf
	opExpectRemoved
	opExpectOwned
)

// fzOp is one operation, with every argument already concrete: the model predicts entity IDs, so
// an op can name an entity spawned earlier in the same tick.
type fzOp struct {
	Kind uint8
	P    uint8 // pointer slot, queue number, owner number, or 1 for "present" in an expectation
	E    world.Entity
	V    int64
	W    int64
}

const (
	outcomeOK uint8 = iota
	outcomeReject
	outcomeError
	outcomePanic
	// outcomeSwallow: the command's function panics, and its system recovers the panic and carries
	// on. The command did not return, so the tick must abort all the same.
	outcomeSwallow
)

// outcomeFor picks a command's outcome from a fuzz byte. One command in four aborts its tick.
func outcomeFor(b byte) uint8 {
	switch b % 8 {
	case 0, 1, 2:
		return outcomeOK
	case 3, 4:
		return outcomeReject
	case 5:
		return outcomeError
	case 6:
		return outcomePanic
	default:
		return outcomeSwallow
	}
}

// What a tick's AbortError carries for each way a fuzz system makes a tick abort.
const (
	fzOpPanic        = "fuzz: op panic"
	fzCommandPanic   = "fuzz: command panic"
	fzRecoveredPanic = "world: a panic inside Cmds.Each was recovered by the system"
)

const (
	fzPtrSlots = 4
	fzOwner    = world.Identity("fuzz")
	fzOwner2   = world.Identity("p:fuzz2")
	fzQueues   = 2 // queue 0 belongs to the run, queue 1 to the shard
	fzOutboxes = 2 // outbox 0 carries fzMail, outbox 1 fzParcel

	// What the Init system builds: see fzModel.init.
	fzInitA     = 1000
	fzInitB     = 3
	fzInitState = 77
	fzInitJob   = 500
)

// fzOwners are the identities a spawn picks its owner from, by fzOp.P.
var fzOwners = [...]world.Identity{fzOwner, fzOwner2, ""}

// fzAddrs are the addresses a post picks its destination from. The core does not look inside an
// address, so one of them is empty.
var fzAddrs = [...]world.Address{"fz.one", "fz.two", ""}

// fzPostTarget packs an outbox number and an address number into fzOp.P.
func fzPostTarget(box, addr uint8) uint8 {
	return box%fzOutboxes + fzOutboxes*(addr%uint8(len(fzAddrs)))
}

// fzCmd is handled by the first fuzz system, fzCmd2 by the second.
type fzCmd struct {
	Ops     world.List[fzOp]
	Outcome uint8
}

type fzCmd2 struct {
	Ops     world.List[fzOp]
	Outcome uint8
}

type fzPre struct {
	Ops      world.List[fzOp]
	SkipEach bool
}

type fzPost struct {
	Ops world.List[fzOp]
}

// fzPre2 is the second system's script before its Each.
type fzPre2 struct {
	Ops world.List[fzOp]
}

// fzUnknown is registered nowhere.
type fzUnknown struct{}

// fzNaNs are NaNs with different bits: the one Go's [math.NaN] returns, the one amd64 computes, the
// one arm64 computes, a signalling one, and one with a payload and its sign set. To a shard they
// are all the same value.
var fzNaNs = [...]uint64{
	0x7ff8000000000001, 0xfff8000000000000, 0x7ff8000000000000, 0x7ff4000000000000, 0xfff800000000beef,
}

// fzNaN returns a NaN whose bits depend on v and on flavour. Two flavours never give the same bits
// for the same v. The two shards of the harness run with different flavours, so every NaN one of
// them holds has other bits in the other, while the model says their states are the same.
func fzNaN(v int64, flavour int) float64 {
	n := uint64(len(fzNaNs))

	return math.Float64frombits(fzNaNs[(uint64(v)%n+uint64(flavour))%n])
}

// fzFloat derives a float from one number: both zeros, both infinities, plain numbers, and a NaN
// three times in eight.
func fzFloat(v int64, flavour int) float64 {
	switch uint64(v) % 8 {
	case 0:
		return 0
	case 1:
		return math.Copysign(0, -1)
	case 2:
		return math.Inf(1)
	case 3:
		return math.Inf(-1)
	case 4:
		return float64(v) / 8
	default:
		return fzNaN(v/8, flavour)
	}
}

// bValue is the fzB the model and the first shard derive from a number.
func bValue(v int64) fzB { return bValueFor(v, 0) }

// bValueFor derives a fzB from one number, covering the cases the comparison of two rows must get
// right: negative zero, NaN, an empty list. flavour picks the bits of a NaN: see fzNaN.
func bValueFor(v int64, flavour int) fzB {
	b := fzB{Name: "n" + strconv.FormatInt(v%4, 10), F: float64(v % 3)}

	switch {
	case v%7 == 0:
		b.F = math.Copysign(0, -1)
	case v%11 == 0:
		b.F = fzNaN(v, flavour)
	}

	for i := range v % 5 {
		b.Items.Append(int32(v + i))
	}

	return b
}
