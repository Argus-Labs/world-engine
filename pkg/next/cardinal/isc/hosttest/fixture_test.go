package hosttest_test

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/rs/zerolog"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/host"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/isc"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/journal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// -------------------------------------------------------------------------------------------------
// What a shard reports
// -------------------------------------------------------------------------------------------------

// The events a shard reports.
const (
	// evRecovered: the links have recovered. The report holds the state the journal gave back.
	evRecovered = "recovered"
	// evStatus: a tick has committed.
	evStatus = "status"
	// evStalled: the journal's storage hangs from now on, on the way to a lost-* kill point.
	evStalled = "stalled"
	// evKill: the process is about to kill itself at Point.
	evKill = "kill"
	// evClosed: the links are closed, at a clean stop.
	evClosed = "closed"
	// evViolation: the host called the link in a way its contract does not allow. Msg says how.
	evViolation = "violation"
	// evBroker: the broker process is ready, on Port.
	evBroker = "broker"
)

// The kill points. See the package documentation.
const (
	pointRecovered      = "recovered"
	pointPosted         = "posted"
	pointPostedDurable  = "posted-durable"
	pointLostPosted     = "lost-posted"
	pointPublished      = "published"
	pointAcked          = "acked"
	pointApplied        = "applied"
	pointLostApplied    = "lost-applied"
	pointAppliedDurable = "applied-durable"
)

// ledgerReport is a Ledger as a report carries it.
type ledgerReport struct {
	Min  uint32      `json:"min"`
	Max  uint32      `json:"max"`
	Sent tallyReport `json:"sent"`
	// GotList is Ledger.Got, in key order.
	GotList  []gotReport `json:"got"`
	Probes   tallyReport `json:"probes"`
	Commands uint64      `json:"commands"`
	First    uint64      `json:"first"`
	Refused  uint64      `json:"refused"`
}

type tallyReport struct {
	Count    uint64 `json:"count"`
	Hash     uint64 `json:"hash"`
	Last     uint64 `json:"last"`
	Bad      uint64 `json:"bad"`
	FirstBad uint64 `json:"first_bad"`
}

type gotReport struct {
	From  string      `json:"from"`
	Tally tallyReport `json:"tally"`
}

func reportTally(t Tally) tallyReport {
	return tallyReport(t)
}

func reportLedger(l *Ledger) ledgerReport {
	out := ledgerReport{
		Min: l.Min, Max: l.Max, Sent: reportTally(l.Sent), Probes: reportTally(l.Probes), Commands: l.Commands,
		First: l.First, Refused: l.Refused,
	}

	for from, tally := range l.Got.All() {
		out.GotList = append(out.GotList, gotReport{From: from, Tally: reportTally(tally)})
	}

	return out
}

// got returns the tally of what the shard applied from one life of the shard at addr.
func (l ledgerReport) got(addr cardinal.Address, life uint32) tallyReport {
	key := gotKey(string(addr), life)

	for i := range l.GotList {
		if l.GotList[i].From == key {
			return l.GotList[i].Tally
		}
	}

	return tallyReport{}
}

// bad returns how many messages the shard applied out of turn, from anyone.
func (l ledgerReport) bad() uint64 {
	var bad uint64

	for i := range l.GotList {
		bad += l.GotList[i].Tally.Bad
	}

	return bad
}

// applied returns how many messages the shard applied, from anyone.
func (l ledgerReport) applied() uint64 {
	var count uint64

	for i := range l.GotList {
		count += l.GotList[i].Tally.Count
	}

	return count
}

// linkReport is an isc.Stats as a report carries it.
type linkReport struct {
	OutboxDepth   int    `json:"outbox_depth"`
	OutboxOldest  uint64 `json:"outbox_oldest"`
	Posted        uint64 `json:"posted"`
	Released      uint64 `json:"released"`
	Published     uint64 `json:"published"`
	Republished   uint64 `json:"republished"`
	PublishErrors uint64 `json:"publish_errors"`
	Unroutable    uint64 `json:"unroutable"`
	Parked        int    `json:"parked"`
	Dropped       uint64 `json:"dropped"`
	AcksAdmitted  uint64 `json:"acks_admitted"`
	AcksCommitted uint64 `json:"acks_committed"`
	Received      uint64 `json:"received"`
	Admitted      uint64 `json:"admitted"`
	Applied       uint64 `json:"applied"`
	Duplicates    uint64 `json:"duplicates"`
	DeadLetters   uint64 `json:"dead_letters"`
	RepliesNotOK  uint64 `json:"replies_not_ok"`
	Stale         uint64 `json:"stale"`
	BrokerAcks    uint64 `json:"broker_acks"`
	Sessions      uint64 `json:"sessions"`
	Queued        int    `json:"queued"`
}

func reportLink(s isc.Stats) linkReport {
	return linkReport{
		OutboxDepth: s.OutboxDepth, OutboxOldest: uint64(s.OutboxOldest),
		Posted: s.Posted, Released: s.Released, Published: s.Published, Republished: s.Republished,
		PublishErrors: s.PublishErrors, Unroutable: s.Unroutable, Parked: s.Parked, Dropped: s.Dropped,
		AcksAdmitted: s.AcksAdmitted, AcksCommitted: s.AcksCommitted,
		Received: s.Received, Admitted: s.Admitted, Applied: s.Applied, Duplicates: s.Duplicates,
		DeadLetters: s.DeadLetters, RepliesNotOK: s.RepliesNotOK, Stale: s.Stale,
		BrokerAcks: s.BrokerAcks, Sessions: s.Sessions, Queued: s.Queued,
	}
}

// report is one line a child writes on file descriptor 3.
type report struct {
	Ev string `json:"ev"`
	// Tick is the shard's last committed tick, and Durable the last one the host reported durable.
	Tick    uint64 `json:"tick"`
	Durable uint64 `json:"durable"`
	// History is the journal's history as the host gave it to the links, in decimal: it is a
	// 64-bit number, and not every reader of JSON keeps one whole.
	History string `json:"history,omitempty"`
	// Outbox is how many messages the shard's outboxes hold, counted in its state.
	Outbox int          `json:"outbox"`
	Ledger ledgerReport `json:"ledger"`
	Link   linkReport   `json:"link"`
	// Ticks is how many ticks this process has run, and Mixed in how many of them the link's
	// inputs followed inputs of the sessions or of the host.
	Ticks uint64 `json:"ticks"`
	Mixed uint64 `json:"mixed"`
	// Calls counts the calls the host has made to the link in this process.
	Calls callsReport `json:"calls"`
	// Point is the kill point of an evKill, StalledAt the tick after which the storage hung, and
	// Lost how many ticks after that one did what the kill point is named after.
	Point     string `json:"point,omitempty"`
	StalledAt uint64 `json:"stalled_at,omitempty"`
	Lost      uint64 `json:"lost,omitempty"`
	// Msg is what an evViolation found.
	Msg string `json:"msg,omitempty"`
	// Port is the port of an evBroker.
	Port int `json:"port,omitempty"`
}

// callsReport counts the host's calls to a link, by method.
type callsReport struct {
	Recovered uint64 `json:"recovered"`
	Admit     uint64 `json:"admit"`
	Committed uint64 `json:"committed"`
	Durable   uint64 `json:"durable"`
	Close     uint64 `json:"close"`
}

// -------------------------------------------------------------------------------------------------
// The fixture: what the two links of one shard share
// -------------------------------------------------------------------------------------------------

// fixture is one shard's inter-shard link as these tests run it: the link inside its checker,
// the probe behind it, and the orders of the test.
type fixture struct {
	game game
	// emit takes the shard's reports. The tick loop's goroutine calls it.
	emit func(report)
	// die kills the process. It does not return.
	die func()

	link    *isc.Link
	checker *checked
	probe   *probe
	// stalled makes the journal's storage hang.
	stalled atomic.Bool

	mu sync.Mutex
	// rate is the Rate the test wants, when it has asked for one.
	rate *Rate
	// point is the armed kill point, and left how many more times it must be reached.
	point string
	left  int
}

// fixtureOptions is what a fixture is built from.
type fixtureOptions struct {
	game    game
	catalog *wire.Catalog
	conn    *nats.Conn
	// meter is where the link registers its metrics: the host's, from linkMeter.
	meter metric.Meter
	// tickRate is the shard's tick rate, and duplicates the inbox stream's duplicate window. Zero
	// means the link's default.
	tickRate   int
	duplicates time.Duration
	log        zerolog.Logger
	emit       func(report)
}

func newFixture(opts fixtureOptions) (*fixture, error) {
	// Everything but the duplicate window is the link's default: these tests run what a game runs.
	link, err := isc.New(isc.Options{
		Address: opts.game.address(), Conn: opts.conn, Catalog: opts.catalog,
		TickRate: opts.tickRate, Duplicates: opts.duplicates, Log: opts.log, Meter: opts.meter,
	})
	if err != nil {
		return nil, fmt.Errorf("build the link: %w", err)
	}

	f := &fixture{game: opts.game, emit: opts.emit, link: link, die: killSelf}
	f.checker = &checked{f: f, inner: link}
	f.probe = &probe{f: f, salt: mix(uint64(time.Now().UnixNano())) | 1}

	return f, nil
}

// limitOutbox is what the game registers with host.Configure for its outboxes, as isc's
// documentation shows: a message is measured as the link publishes it, envelope and header, and
// the largest the shard may post is the broker's default max_payload, unless the environment
// (CARDINAL_OUTBOX_MESSAGE_BYTES) says otherwise. A post the broker would refuse is then refused
// by Post.To in the tick that posts it. The host's replay mode needs the same limits as the
// shard it replays: they are part of the config hash it checks the journal with.
func limitOutbox(o *host.Options, addr cardinal.Address) {
	o.Outbox.Size = isc.Sizer(addr, o.Lock, o.Codecs...)

	if o.Outbox.MessageBytes == 0 {
		o.Outbox.MessageBytes = isc.DefaultMaxPayload
	}
}

// linkMeter is the meter the game gives its link: from the host's meter provider, which is
// Options.MeterProvider or else the process's global one. host.Run installs the global provider
// after Configure has run; a meter taken from it before then records to the one installed.
func linkMeter(o *host.Options) metric.Meter {
	provider := o.MeterProvider
	if provider == nil {
		provider = otel.GetMeterProvider()
	}

	return provider.Meter(isc.MeterName)
}

// killSelf kills the process the way nothing in it can catch or delay.
func killSelf() {
	_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)

	// The signal is on its way. Nothing more happens on this goroutine.
	select {}
}

// links returns the fixture's links, in the order the host is given them: the link first, so
// that its inputs follow the sessions' and precede the probe's.
func (f *fixture) links() []host.Link {
	return []host.Link{f.checker, f.probe}
}

// wrapStorage is the fixture's host.Options.WrapStorage.
func (f *fixture) wrapStorage(inner journal.Storage) journal.Storage {
	return &stallingStorage{Storage: inner, stalled: &f.stalled}
}

// setRate asks for a posting rate. The probe admits it as a signal until the state has it.
func (f *fixture) setRate(rate Rate) {
	f.mu.Lock()
	f.rate = &rate
	f.mu.Unlock()
}

func (f *fixture) wantedRate() (Rate, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.rate == nil {
		return Rate{}, false
	}

	return *f.rate, true
}

// arm sets the kill point: the process dies the nth time it is reached.
func (f *fixture) arm(point string, nth int) {
	f.mu.Lock()
	f.point, f.left = point, max(nth, 1)
	f.mu.Unlock()
}

// armed reports whether point is the armed kill point.
func (f *fixture) armed(point string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.point == point
}

// reached counts one arrival at a kill point, and kills the process when it is the armed point's
// last. The tick loop's goroutine calls it.
func (f *fixture) reached(point string) {
	f.mu.Lock()

	if f.point != point {
		f.mu.Unlock()

		return
	}

	f.left--
	last := f.left <= 0
	f.mu.Unlock()

	if last {
		f.kill(point)
	}
}

// kill reports the kill and kills the process.
func (f *fixture) kill(point string) {
	r := f.snapshot(evKill)
	r.Point = point
	r.StalledAt = uint64(f.checker.stalledAt)
	r.Lost = f.checker.lostTicks

	f.emit(r)
	f.die()
}

// violatef reports a call the link's contract does not allow.
func (f *fixture) violatef(format string, args ...any) {
	r := f.snapshot(evViolation)
	r.Msg = fmt.Sprintf(format, args...)

	f.emit(r)
}

// snapshot returns a report of the shard as it stands. The tick loop's goroutine calls it,
// between ticks.
func (f *fixture) snapshot(ev string) report {
	c := f.checker

	r := report{
		Ev: ev, Tick: uint64(c.tick), Durable: uint64(c.durable), Ticks: c.ticks, Mixed: c.mixed,
		Link: reportLink(f.link.Stats()), Calls: c.calls,
	}

	if c.shard == nil {
		return r
	}

	if c.history != 0 {
		r.History = strconv.FormatUint(c.history, 10)
	}

	if ledger, ok := cardinal.GetSingleton[Ledger](c.shard); ok {
		r.Ledger = reportLedger(&ledger)
	}

	view := c.shard.View()
	for i := range view.Outboxes() {
		r.Outbox += view.Outbox(i).Len()
	}

	return r
}

// -------------------------------------------------------------------------------------------------
// The checker: the link, with every call the host makes checked against the link's contract
// -------------------------------------------------------------------------------------------------

// The phases of a link's life, as the host's calls move it through them.
const (
	phaseNew = iota
	// phaseBetween: between two ticks.
	phaseBetween
	// phaseAdmitted: Admit has run and its tick has not been reported.
	phaseAdmitted
	phaseClosed
)

// expected is what the reply to one of the link's inputs must say.
type expected struct {
	seq    uint64
	sender cardinal.Identity
}

// tickCount is a tick and how many messages it posted.
type tickCount struct {
	tick  cardinal.TickNum
	count uint64
}

// checked is an isc.Link as a host.Link, with the host's calls checked against what the link
// needs (isc's package documentation and host.Link), and with the kill points.
//
// What it checks: Recovered comes first and once, with a history that is not zero and a durable
// tick the shard has reached; then Admit and Committed alternate, one tick apart; Committed
// brings exactly the replies to the inputs the link's Admit appended, in order, all ok; Durable
// comes between ticks, never goes back and never passes the last committed tick; Close comes
// once, last, after a Durable that covered the last tick; and no two calls run at once. It also
// holds the link to what DESIGN.md calls S1: what a tick posted is handed to a publisher only
// once the host has reported the tick durable.
type checked struct {
	f     *fixture
	inner *isc.Link

	busy  atomic.Int32
	phase int
	shard *cardinal.Shard
	// history is what Recovered was given.
	history uint64
	// tick is the last committed tick and durable the last one reported durable.
	tick    cardinal.TickNum
	durable cardinal.TickNum
	ticks   uint64
	mixed   uint64
	calls   callsReport

	// want is what the replies of the tick being run must say, and commands how many of the
	// link's inputs in it are messages from the other shard.
	want     []expected
	commands int
	// posted lists the ticks whose posts wait for durability, and applied the ticks that took
	// inbound messages and whose durability the link has not been told.
	posted  []tickCount
	applied []cardinal.TickNum
	// stalledAt is the tick after which the journal's storage hangs, on the way to a lost-* point,
	// and lostTicks how many ticks since then did what the point is named after.
	stalledAt cardinal.TickNum
	lostTicks uint64
}

var (
	_ host.Link         = (*checked)(nil)
	_ host.OperableLink = (*checked)(nil)
	// The link itself offers operators its parked destinations: the alias isc.ParkedDestination
	// and host.ParkedDestination are one type.
	_ host.OperableLink = (*isc.Link)(nil)
)

// enter notes a call in progress.
func (c *checked) enter(call string) func() {
	if c.busy.Add(1) != 1 {
		c.f.violatef("%s ran beside another call", call)
	}

	return func() { c.busy.Add(-1) }
}

func (c *checked) Recovered(shard *cardinal.Shard, history uint64, durable cardinal.TickNum) error {
	defer c.enter("Recovered")()

	c.calls.Recovered++

	if c.phase != phaseNew {
		c.f.violatef("Recovered was called in phase %d", c.phase)
	}

	if history == 0 {
		c.f.violatef("Recovered was given history 0")
	}

	if durable > shard.TickNum() {
		c.f.violatef("Recovered was given durable tick %d, and the shard is at tick %d", durable, shard.TickNum())
	}

	c.shard, c.history = shard, history
	c.tick, c.durable = shard.TickNum(), durable

	if err := c.inner.Recovered(shard, history, durable); err != nil {
		return err //nolint:wrapcheck // the link's own error, for the host
	}

	c.phase = phaseBetween

	// What the recovered outboxes hold from ticks that are not durable yet waits, as the posts of
	// such a tick do.
	waiting := make(map[cardinal.TickNum]uint64)

	view := shard.View()
	for i := range view.Outboxes() {
		box := view.Outbox(i)
		for j := range box.Len() {
			if id := box.Message(j).ID; id.Tick > durable {
				waiting[id.Tick]++
			}
		}
	}

	for tick := durable + 1; tick <= c.tick; tick++ {
		if n := waiting[tick]; n > 0 {
			c.posted = append(c.posted, tickCount{tick: tick, count: n})
		}
	}

	c.checkWaiting("Recovered")
	c.f.reached(pointRecovered)

	return nil
}

func (c *checked) Admit(dst []cardinal.Input) []cardinal.Input {
	defer c.enter("Admit")()

	c.calls.Admit++

	if c.phase != phaseBetween {
		c.f.violatef("Admit was called in phase %d", c.phase)
	}

	c.phase = phaseAdmitted

	// The broker has a message and no tick has been told: the acknowledgement is what this Admit
	// would add.
	if stats := c.inner.Stats(); stats.Published > stats.AcksAdmitted {
		c.f.reached(pointPublished)
	}

	before := len(dst)
	dst = c.inner.Admit(dst)

	c.want, c.commands = c.want[:0], 0

	for i := before; i < len(dst); i++ {
		in := &dst[i]
		c.want = append(c.want, expected{seq: in.Seq, sender: in.Sender})

		switch in.Body.(type) {
		case *cardinal.OutboxAck, *isc.Arrived:
		default:
			c.commands++
		}
	}

	if before > 0 && len(dst) > before {
		c.mixed++
	}

	return dst
}

func (c *checked) Committed(res *cardinal.TickResult, replies []cardinal.Reply) {
	defer c.enter("Committed")()

	c.calls.Committed++

	if c.phase != phaseAdmitted {
		c.f.violatef("Committed(%d) was called in phase %d", res.Tick, c.phase)
	}

	c.phase = phaseBetween

	if res.Tick != c.tick+1 {
		c.f.violatef("Committed(%d) followed tick %d", res.Tick, c.tick)
	}

	c.tick = res.Tick
	c.ticks++

	c.checkReplies(res.Tick, replies)

	// Read before the link has them: they are the host's, and valid during the call.
	posted, acked := len(res.Changes.Outbox), len(res.Changes.OutboxAcked)

	c.inner.Committed(res, replies)

	if posted > 0 {
		c.posted = append(c.posted, tickCount{tick: res.Tick, count: uint64(posted)})
	}

	if c.commands > 0 {
		c.applied = append(c.applied, res.Tick)
	}

	c.checkWaiting("Committed")

	if posted > 0 {
		c.f.reached(pointPosted)
	}

	if acked > 0 {
		c.f.reached(pointAcked)
	}

	if c.commands > 0 {
		c.f.reached(pointApplied)
	}

	c.lost(res.Tick, posted > 0, c.commands > 0)
}

// checkReplies holds the replies the host handed over to the inputs the link appended.
func (c *checked) checkReplies(tick cardinal.TickNum, replies []cardinal.Reply) {
	if len(replies) != len(c.want) {
		c.f.violatef("Committed(%d) brought %d replies for the link's %d inputs", tick, len(replies), len(c.want))

		return
	}

	for i := range replies {
		reply, want := &replies[i], c.want[i]

		if reply.Seq != want.seq || reply.Sender != want.sender {
			c.f.violatef("Committed(%d): reply %d is to input %d of %q, and the link's input %d was %d of %q",
				tick, i, reply.Seq, reply.Sender, i, want.seq, want.sender)
		}

		// Nothing in this game refuses an input of the link's.
		if !reply.OK() {
			c.f.violatef("Committed(%d): reply %d is %s: %s", tick, i, reply.Code, reply.Message)
		}
	}
}

// lostTicksBeforeKill is how many ticks must do what a lost-* kill point is named after, with the
// journal's storage hung, before the process dies. It is many, so that a host that called such a
// tick durable, or a link that let one of its messages or acknowledgements out, has every chance
// to: the host looks at the journal's watermark at the boundary of each of those ticks.
const lostTicksBeforeKill = 40

// lost is the steps of the lost-* kill points: the journal's storage hangs; then ticks that the
// log therefore cannot hold do what the point is named after; then the process dies.
func (c *checked) lost(tick cardinal.TickNum, posted, applied bool) {
	lostPosted, lostApplied := c.f.armed(pointLostPosted), c.f.armed(pointLostApplied)
	if !lostPosted && !lostApplied {
		return
	}

	if c.stalledAt == 0 {
		c.f.mu.Lock()
		c.f.left--
		begin := c.f.left <= 0
		c.f.mu.Unlock()

		if begin {
			// The record of every tick after this one is handed to the storage after it has hung.
			c.f.stalled.Store(true)
			c.stalledAt = tick

			r := c.f.snapshot(evStalled)
			r.StalledAt = uint64(tick)
			c.f.emit(r)
		}

		return
	}

	if (lostPosted && posted) || (lostApplied && applied) {
		c.lostTicks++
	}

	if c.lostTicks < lostTicksBeforeKill {
		return
	}

	if lostPosted {
		c.f.kill(pointLostPosted)
	}

	c.f.kill(pointLostApplied)
}

func (c *checked) Durable(through cardinal.TickNum) {
	defer c.enter("Durable")()

	c.calls.Durable++

	if c.phase != phaseBetween {
		c.f.violatef("Durable(%d) was called in phase %d", through, c.phase)
	}

	if through < c.durable {
		c.f.violatef("Durable(%d) went back from %d", through, c.durable)
	}

	if through > c.tick {
		c.f.violatef("Durable(%d) is beyond the last committed tick, %d", through, c.tick)
	}

	c.durable = through

	// The ticks are durable and the link has not been told: it has published nothing they posted
	// and acknowledged nothing they took.
	if len(c.posted) > 0 && c.posted[0].tick <= through {
		c.f.reached(pointPostedDurable)
	}

	if len(c.applied) > 0 && c.applied[0] <= through {
		c.f.reached(pointAppliedDurable)
	}

	c.inner.Durable(through)

	n := 0
	for n < len(c.posted) && c.posted[n].tick <= through {
		n++
	}

	c.posted = c.posted[:copy(c.posted, c.posted[n:])]

	n = 0
	for n < len(c.applied) && c.applied[n] <= through {
		n++
	}

	c.applied = c.applied[:copy(c.applied, c.applied[n:])]

	c.checkWaiting("Durable")
}

// checkWaiting holds the link to S1: the messages it has not handed to a publisher are exactly
// the ones posted by ticks the host has not reported durable.
func (c *checked) checkWaiting(after string) {
	var want uint64
	for _, p := range c.posted {
		want += p.count
	}

	stats := c.inner.Stats()
	if got := stats.Posted - stats.Released; got != want {
		c.f.violatef(
			"after %s at tick %d, durable %d: the link holds back %d messages, and the ticks not yet durable posted %d",
			after, c.tick, c.durable, got, want,
		)
	}
}

// Parked, Retry and Drop are the link's operations, which the host serves to operators. They may
// be called from any goroutine, beside the host's other calls, and are not held to the order of
// those.
func (c *checked) Parked() []host.ParkedDestination { return c.inner.Parked() }
func (c *checked) Retry(to cardinal.Address) error  { return c.inner.Retry(to) } //nolint:wrapcheck // the link's own
func (c *checked) Drop(to cardinal.Address) error   { return c.inner.Drop(to) }  //nolint:wrapcheck // the link's own

func (c *checked) Close(ctx context.Context) error {
	defer c.enter("Close")()

	c.calls.Close++

	if c.phase != phaseBetween {
		c.f.violatef("Close was called in phase %d", c.phase)
	}

	c.phase = phaseClosed

	if c.durable != c.tick {
		c.f.violatef("Close: the last Durable covered tick %d, and the shard is at tick %d", c.durable, c.tick)
	}

	return c.inner.Close(ctx) //nolint:wrapcheck // the link's own error, for the host
}

// -------------------------------------------------------------------------------------------------
// The probe: a link of the fixture's own
// -------------------------------------------------------------------------------------------------

// statusEvery is how many ticks may pass without a status report when nothing has changed.
const statusEvery = 8

// probe is the second link of a shard. It admits a Probe signal in every tick through one value
// it uses again, as a link may: a host that kept an input past its tick, or a journal that read
// one late, would find another tick's number in it, and the game's tally of the signals would
// show it, in the live run or in a replay. It carries the test's orders to the game as signals,
// and it reports the shard's state after every tick.
type probe struct {
	f     *fixture
	shard *cardinal.Shard
	salt  uint64

	// body and rate are the values the probe's inputs point at.
	body Probe
	rate Rate
	// n is the N of the last Probe admitted, current the rate the state holds, and admitted how
	// many inputs the last Admit appended.
	n        uint64
	current  Rate
	admitted int

	// sent is what the last status report said, and at the tick it was sent at.
	sent statusKey
	at   cardinal.TickNum
}

// statusKey is what makes a status worth reporting when it changes.
type statusKey struct {
	min, max  uint32
	sent, got uint64
	commands  uint64
	outbox    int
	link      linkReport
}

var _ host.Link = (*probe)(nil)

func (p *probe) Recovered(shard *cardinal.Shard, _ uint64, _ cardinal.TickNum) error {
	p.shard = shard

	if ledger, ok := cardinal.GetSingleton[Ledger](shard); ok {
		p.n = ledger.Probes.Last
		p.current = Rate{Min: ledger.Min, Max: ledger.Max}
	}

	p.f.emit(p.f.snapshot(evRecovered))

	return nil
}

func (p *probe) Admit(dst []cardinal.Input) []cardinal.Input {
	p.n++
	p.body = Probe{N: p.n, Salt: p.salt}
	p.admitted = 1

	dst = append(dst, cardinal.Input{Sender: cardinal.HostIdentity, Seq: p.n, Body: &p.body})

	if want, ok := p.f.wantedRate(); ok && want != p.current {
		p.rate = want
		p.admitted++

		dst = append(dst, cardinal.Input{Sender: cardinal.HostIdentity, Seq: p.n, Body: &p.rate})
	}

	return dst
}

func (p *probe) Committed(res *cardinal.TickResult, replies []cardinal.Reply) {
	if len(replies) != p.admitted {
		p.f.violatef("Committed(%d) brought the probe %d replies for its %d inputs",
			res.Tick, len(replies), p.admitted)
	}

	for i := range replies {
		if reply := &replies[i]; reply.Seq != p.n || !reply.Sender.IsHost() || !reply.OK() {
			p.f.violatef("Committed(%d): the probe's reply %d is to input %d of %q, %s: %s",
				res.Tick, i, reply.Seq, reply.Sender, reply.Code, reply.Message)
		}
	}

	// The tick has returned, so the values are the probe's again. Whoever reads them from here on
	// reads this.
	p.body = Probe{N: ^uint64(0), Salt: ^uint64(0)}
	p.rate = Rate{Min: ^uint32(0), Max: ^uint32(0)}

	r := p.f.snapshot(evStatus)
	p.current = Rate{Min: r.Ledger.Min, Max: r.Ledger.Max}

	key := statusKey{
		min: r.Ledger.Min, max: r.Ledger.Max, sent: r.Ledger.Sent.Count, got: r.Ledger.applied(),
		commands: r.Ledger.Commands, outbox: r.Outbox, link: r.Link,
	}

	if key != p.sent || res.Tick >= p.at+statusEvery {
		p.sent, p.at = key, res.Tick

		p.f.emit(r)
	}
}

func (p *probe) Durable(cardinal.TickNum) {}

func (p *probe) Close(context.Context) error {
	// The link before this one is closed: the report is of the shard as the process leaves it.
	p.f.emit(p.f.snapshot(evClosed))

	return nil
}

// -------------------------------------------------------------------------------------------------
// Storage that can hang
// -------------------------------------------------------------------------------------------------

// stallingStorage is a journal storage that hangs once it is told to, as a disk that stopped
// answering would: what the journal's writer hands it from then on never reaches the log.
type stallingStorage struct {
	journal.Storage

	stalled *atomic.Bool
}

func (s *stallingStorage) hang() {
	if s.stalled.Load() {
		select {}
	}
}

func (s *stallingStorage) AppendSegment(ctx context.Context, id uint64, data []byte) error {
	s.hang()

	return s.Storage.AppendSegment(ctx, id, data) //nolint:wrapcheck // a storage in front of a storage
}

func (s *stallingStorage) SyncSegment(ctx context.Context, id uint64) error {
	s.hang()

	return s.Storage.SyncSegment(ctx, id) //nolint:wrapcheck // a storage in front of a storage
}

func (s *stallingStorage) WriteSnapshot(ctx context.Context, tick uint64, data []byte) error {
	s.hang()

	return s.Storage.WriteSnapshot(ctx, tick, data) //nolint:wrapcheck // a storage in front of a storage
}
