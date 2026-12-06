package hosttest_test

import (
	"context"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/transport"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
	cardinalv2 "github.com/argus-labs/world-engine/proto/gen/go/worldengine/cardinal/v2"
)

// player is a client of one shard: a session, on which it sends Send commands. Its commands are
// inputs of the sessions, which the host puts before the link's in a tick, so a shard with a
// player runs ticks in which the link's replies are not the first.
type player struct {
	sess   *transport.ClientSession
	cancel context.CancelFunc
	idle   func()
	// done is closed when the session's stream has ended.
	done chan struct{}

	typeID uint32
	codec  wire.Codec[Send]
	seq    uint64
}

// openPlayer opens a session on the shard at url, as the player named name. catalog is the
// shard's game's.
func openPlayer(url string, catalog *wire.Catalog, name string) (*player, error) {
	entry, ok := catalog.ByName(mailModule + ".Send")
	if !ok {
		return nil, fmt.Errorf("the game has no %s.Send", mailModule)
	}

	codec, err := wire.CodecFor[Send](catalog)
	if err != nil {
		return nil, fmt.Errorf("the codec of Send: %w", err)
	}

	client, idle := transport.NewH2CClient()
	ctx, cancel := context.WithCancel(context.Background())

	hash := catalog.SchemaHash()
	hello := &cardinalv2.ClientHello{ProtocolEpoch: catalog.Epoch(), SchemaHash: hash[:]}

	header := http.Header{}
	header.Set(transport.DevPlayerIDHeader, name)

	sess, err := transport.NewClient(client, url).Open(ctx, hello, header)
	if err != nil {
		cancel()
		idle()

		return nil, fmt.Errorf("open a session on %s: %w", url, err)
	}

	p := &player{sess: sess, cancel: cancel, idle: idle, done: make(chan struct{}), typeID: entry.ID, codec: codec}

	// The frames are read and dropped: a session whose client does not read is ended as lagging.
	go func() {
		defer close(p.done)

		for {
			if _, err := sess.Receive(); err != nil {
				return
			}
		}
	}()

	return p, nil
}

// send asks the shard to post count more messages. It reports whether the session took it.
func (p *player) send(count uint32) bool {
	p.seq++

	return p.sess.Send(p.seq, p.typeID, p.codec.Append(nil, &Send{Count: count})) == nil
}

// close ends the session.
func (p *player) close() {
	p.cancel()
	<-p.done
	p.idle()
}

// crowd keeps a player on each shard of a world, sending a command every few ticks, for as long
// as it runs. A player whose shard's process has gone opens a session on the next one.
type crowd struct {
	stop chan struct{}
	wg   sync.WaitGroup
}

// play starts a player on each shard. They play until the scenario ends.
func (w *world) play() {
	c := &crowd{stop: make(chan struct{})}

	for _, s := range w.shards() {
		_, catalog, err := wireOf(s.game.modules())
		require.NoError(w.t, err)

		c.wg.Go(func() { c.run(s, catalog) })
	}

	w.t.Cleanup(c.leave)

	w.crowd = c
}

func (c *crowd) run(s *shard, catalog *wire.Catalog) {
	var (
		p   *player
		url string
	)

	defer func() {
		if p != nil {
			p.close()
		}
	}()

	// Pacing: about one command every eight ticks. Nothing waits on it.
	pace := time.NewTicker(8 * time.Second / testTickRate)
	defer pace.Stop()

	for {
		select {
		case <-c.stop:
			return
		case <-pace.C:
		}

		s.mu.Lock()
		now := s.url
		s.mu.Unlock()

		if p != nil && (now != url || !p.send(1)) {
			p.close()
			p = nil
		}

		if p == nil && now != "" {
			// A shard that is starting or was just killed refuses: the next round tries again.
			if opened, err := openPlayer(now, catalog, "player-"+s.name()); err == nil {
				p, url = opened, now
			}
		}
	}
}

// leave ends the players. It may be called more than once.
func (c *crowd) leave() {
	select {
	case <-c.stop:
	default:
		close(c.stop)
	}

	c.wg.Wait()
}
