package golden

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// FileSuffix ends the name of a scenario's file under corpus/.
const FileSuffix = ".golden"

// digestOver is how long an expectation may be before a script that digests replaces it with
// its SHA-256.
const digestOver = 1024

// Script records one scenario of the corpus: every step is played to the reference [Client] as
// it is written down, and what the client then holds becomes the step's expectation. Feed it the
// bytes a session carries, wherever they come from: built by hand, or taken from a real frame
// builder.
type Script struct {
	// Digest makes every long expectation a SHA-256 instead of the JSON itself, for scenarios
	// whose state is large.
	Digest bool

	client *Client
	text   strings.Builder
	// commented says that the last line written is a comment.
	commented bool
	// The counts of what the script holds, for a test to report.
	messages int
	steps    int
}

// NewScript starts a scenario over the shard whose catalog and lock are given. The schema name
// tells a client's test which generated code the frames are for.
func NewScript(schema string, cat *wire.Catalog, lock *wire.Lock) *Script {
	s := &Script{client: NewClient(cat, lock)}

	s.text.WriteString("# Cardinal golden frame corpus. Do not edit: clients/golden/doc.go describes the format,\n")
	s.text.WriteString("# and `go test ./clients/golden -run TestCorpus -update` writes the files.\n")
	fmt.Fprintf(&s.text, "schema %s\n", schema)

	return s
}

// Comment writes a line that says what the next steps are about. Lines that follow each other
// make one paragraph.
func (s *Script) Comment(text string) {
	if !s.commented {
		s.text.WriteByte('\n')
	}

	s.commented = true
	s.text.WriteString("# " + text + "\n")
}

// Session is the step in which a new client takes the place of the one so far: it holds nothing
// and has no stream. A scenario starts with one without saying so.
func (s *Script) Session() {
	s.client = NewClient(s.client.cat, s.client.lock)
	s.step("session", nil)
}

// Connect is the step in which the client opens a stream and sends its hello.
func (s *Script) Connect() {
	s.step("connect", s.client.Connect())
}

// Recv is the step in which the shard sends one ServerMessage.
func (s *Script) Recv(message []byte) {
	s.client.Receive(message)
	s.messages++
	s.step("recv", message)
}

// Command is the step in which the client sends a command with the given body.
func (s *Script) Command(body any) error {
	message, err := s.client.Send(body)
	if err != nil {
		return err
	}

	s.step("command", message)

	return nil
}

// Ask is the step in which the application asks for a command and the client does not send it,
// because its number would be Window or more above the oldest command without a reply. It fails
// when the client would have sent the command.
func (s *Script) Ask(body any) error {
	message, err := s.client.Would(body)
	if err != nil {
		return err
	}

	if _, err = s.client.Send(body); !errors.Is(err, ErrBacklog) {
		return fmt.Errorf("golden: the client did not hold the command back: %w", err)
	}

	s.step("ask", message)

	return nil
}

// Close is the step in which the stream ends.
func (s *Script) Close() {
	s.client.Close()
	s.step("close", nil)
}

// Superseded is the step in which the shard ends the stream because a newer session of the same
// identity replaced this one.
func (s *Script) Superseded() {
	s.client.Superseded()
	s.step("superseded", nil)
}

// Abandon is the step in which the application gives up the commands that wait for a reply.
func (s *Script) Abandon() {
	s.client.Abandon()
	s.step("abandon", nil)
}

func (s *Script) step(verb string, message []byte) {
	s.steps++
	s.commented = false
	s.text.WriteString(verb)

	if message != nil {
		s.text.WriteString(" " + hex.EncodeToString(message))
	}

	// What the client sent by itself because of the step: the commands it sends again.
	for _, sent := range s.client.Sent() {
		s.text.WriteString("\nsend " + hex.EncodeToString(sent))
	}

	want := s.client.Want()
	if s.Digest && len(want) > digestOver {
		sum := sha256.Sum256([]byte(want))
		fmt.Fprintf(&s.text, "\nwant-sha256 %x\n", sum)

		return
	}

	s.text.WriteString("\nwant " + want + "\n")
}

// Bytes returns the scenario as the text of its file.
func (s *Script) Bytes() []byte {
	return []byte(s.text.String())
}

// Messages returns how many ServerMessages the scenario holds, and Steps how many steps, each of
// which carries one expectation.
func (s *Script) Messages() int { return s.messages }

// Steps returns how many steps the scenario holds.
func (s *Script) Steps() int { return s.steps }
