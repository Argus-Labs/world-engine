package chat

import (
	"fmt"
	"log/slog"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/template/multi-shard/pkg/bridge"
)

const (
	// Announcer is the author of the lines the shard writes itself.
	Announcer = "game"
	// MaxLines is how many lines the log keeps.
	MaxLines = 100
	// MaxText is the longest text a player may say, in bytes.
	MaxText = 280
)

// member returns the entity that holds what the chat knows of the identity.
func member(world cardinal.Entities, members cardinal.Read[Member], id cardinal.Identity) (cardinal.Entity, bool) {
	for e := range world.OwnedBy(id) {
		if members.Has(e) {
			return e, true
		}
	}

	return 0, false
}

// scribe is the handles a system needs to write a line of the log.
type scribe struct {
	world cardinal.Entities
	lines cardinal.Write[Line]
	log   cardinal.WriteSingleton[Log]
	spoke cardinal.Emit[Spoke]
}

// write adds a line to the log, owned by owner, and tells the clients.
func (s scribe) write(t cardinal.Tick, owner cardinal.Identity, author, text string) {
	count := s.log.Mut()
	count.Written++

	e := s.world.Spawn(owner)
	s.lines.Set(e, Line{Seq: count.Written, Author: author, Text: text, At: t.Number})
	s.spoke.Send(Spoke{Author: author, Text: text})
}

// HearGameSystem takes what the game shard reports: a player joined or moved. The chat remembers
// the player's name and place, and says so in the log.
type HearGameSystem struct {
	// Moved is declared in the bridge module as a command that accepts shards. Its sender is the
	// game shard's identity, and the link has made sure that each message arrives once.
	Commands cardinal.Cmds[bridge.Moved]
	World    cardinal.Entities
	Members  cardinal.Write[Member]
	Lines    cardinal.Write[Line]
	Log      cardinal.WriteSingleton[Log]
	Spoke    cardinal.Emit[Spoke]
}

// Run implements the system.
func (s HearGameSystem) Run(t cardinal.Tick) {
	log := scribe{world: s.World, lines: s.Lines, log: s.Log, spoke: s.Spoke}

	s.Commands.Each(func(cmd cardinal.Cmd[bridge.Moved]) error {
		moved := cmd.Body

		e, known := member(s.World, s.Members.Read, moved.Player)
		if !known {
			e = s.World.Spawn(moved.Player)
		}

		s.Members.Set(e, Member{Nickname: moved.Nickname, X: moved.X, Y: moved.Y})

		log.write(t, cardinal.HostIdentity, Announcer,
			fmt.Sprintf("%s is at (%d, %d)", moved.Nickname, moved.X, moved.Y))

		return nil
	})
}

// SaySystem writes what a player says into the log, and tells the game shard.
type SaySystem struct {
	Commands cardinal.Cmds[Say]
	World    cardinal.Entities
	Members  cardinal.Read[Member]
	Lines    cardinal.Write[Line]
	Log      cardinal.WriteSingleton[Log]
	Spoke    cardinal.Emit[Spoke]
	ToGame   cardinal.Post[bridge.Said]
	Logger   cardinal.Log

	// Config is the shard's configuration. A field that is not a handle is set once, in the
	// manifest, and never changes.
	Config Config
}

// Run implements the system.
func (s SaySystem) Run(t cardinal.Tick) {
	log := scribe{world: s.World, lines: s.Lines, log: s.Log, spoke: s.Spoke}

	s.Commands.Each(func(cmd cardinal.Cmd[Say]) error {
		text := cmd.Body.Text

		switch {
		case text == "":
			return cardinal.Reject("say something")
		case len(text) > MaxText:
			return cardinal.Rejectf("a line holds at most %d bytes", MaxText)
		}

		// A player the game shard has not reported yet speaks under its identity.
		author := string(cmd.Sender)
		if e, known := member(s.World, s.Members, cmd.Sender); known {
			m, _ := s.Members.Get(e)
			author = m.Nickname
		}

		log.write(t, cmd.Sender, author, text)

		// A posted message is kept until the game shard has it: it leaves when this tick is
		// durable, and again after a crash, until the broker has accepted it. The outbox refuses a
		// post when the game shard has been away so long that its messages fill the outbox, or
		// when the message is larger than the broker takes. The line stays in the chat's log; the
		// game does not show it.
		if err := s.ToGame.To(s.Config.game(), bridge.Said{Player: cmd.Sender, Text: text}); err != nil {
			s.Logger.Warn("the game shard is not told what a player said",
				slog.String("player", string(cmd.Sender)), slog.String("error", err.Error()))
		}

		return nil
	})
}

// TrimLogSystem removes the lines that are older than the newest MaxLines.
type TrimLogSystem struct {
	World cardinal.Entities
	Lines cardinal.Read[Line]
	Log   cardinal.ReadSingleton[Log]
}

// Run implements the system.
func (s TrimLogSystem) Run(cardinal.Tick) {
	written := s.Log.Get().Written
	if written <= MaxLines {
		return
	}

	for e, line := range s.Lines.All() {
		if line.Seq <= written-MaxLines {
			s.World.Destroy(e)
		}
	}
}
