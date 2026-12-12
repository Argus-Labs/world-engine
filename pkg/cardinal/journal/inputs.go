package journal

import (
	"errors"
	"fmt"
	"reflect"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/cardinal"
	"github.com/argus-labs/world-engine/pkg/cardinal/wire"
)

// ErrMalformedInput reports an input body that its wire codec will not decode again. The one
// body a shard runs that is like that is a value nested deeper than [wire.MaxDepth], which takes
// a type that holds itself through a List or a Map. A tick that ran such an input cannot be
// replayed, so the journal refuses to make it durable, and stops.
//
// A string that is not valid UTF-8 is not such a body: the log gives it back as it was.
var ErrMalformedInput = errors.New("journal: an input body does not decode")

// unknownBody stands in, when a record is replayed, for an input whose body was of a type the
// shard had not registered. The shard refuses it the way it refused the original.
type unknownBody struct{}

// inputType is one type a shard takes as input: a command, an External signal, or the
// acknowledgement of an outbox message.
type inputType struct {
	// mark is what the log writes for the type: its wire type ID, or ackMark.
	mark uint64
	name string
	// codec is the type's wire codec. An acknowledgement has none: wire encodes it by itself.
	codec   *wire.RowCodec
	typ     reflect.Type
	command bool
	// durable is set for a command the game declared durable (cardinal.Durable): the commit record
	// of a tick holds the reply the tick gave it.
	durable bool
	ack     bool
	// unbounded is set for a type whose values can nest without limit, and so deeper than the
	// codec will decode: see unboundedTypes. Only a body of such a type needs checking before it
	// is made durable.
	unbounded bool
	// scratch is a value of typ that a body passed by value is copied into to be encoded: the
	// codec needs an address and a value inside an interface has none to give.
	scratch    reflect.Value
	scratchPtr unsafe.Pointer
	// nilBody is a nil pointer to typ, boxed.
	nilBody any
	// pool holds the values a replayed record's bodies are decoded into. The shard copies a body
	// before Tick returns, so the pool is reused from one record to the next.
	pool []pooledBody
	used int
}

type pooledBody struct {
	ptr   unsafe.Pointer
	boxed any
}

// inputRef is how an inputTable finds a body's type: by the value type or by a pointer to it.
type inputRef struct {
	typ     *inputType
	pointer bool
}

// inputTable encodes the bodies of a shard's inputs for the log and decodes them back. It is not
// safe for concurrent use: the journal's writer has a table of its own.
type inputTable struct {
	byGo map[reflect.Type]inputRef
	byID map[uint32]*inputType
	// ack is the acknowledgement of an outbox message, which every shard takes and no catalog
	// lists.
	ack *inputType
	// durable is set when the shard has a durable command: only then does a commit record hold
	// replies.
	durable bool
	// touched lists the types whose pools the last decode drew on.
	touched []*inputType
}

// newInputTable finds, in the catalog, the codec of every type the shard takes as input.
// unbounded names the types whose values can nest without limit, by wire name.
func newInputTable(
	schema []cardinal.SchemaEntry, catalog *wire.Catalog, unbounded map[string]bool,
) (*inputTable, error) {
	t := &inputTable{byGo: make(map[reflect.Type]inputRef), byID: make(map[uint32]*inputType)}

	for i := range schema {
		entry := &schema[i]

		command := entry.Kind == cardinal.KindCommand
		if !command && (entry.Kind != cardinal.KindSignal || !entry.External) {
			continue
		}

		bound, ok := catalog.ByType(entry.Type)
		if !ok {
			return nil, fmt.Errorf("%w: input type %s is not in the catalog", wire.ErrNotBound, entry.Name)
		}

		it := newInputType(entry.Type, entry.Name)
		it.mark, it.codec, it.command, it.unbounded = uint64(bound.ID), bound.Codec, command, unbounded[bound.Name]
		it.durable = command && entry.Durable
		t.durable = t.durable || it.durable

		t.add(it)
		t.byID[bound.ID] = it
	}

	t.ack = newInputType(reflect.TypeFor[cardinal.OutboxAck](), "OutboxAck")
	t.ack.mark, t.ack.ack = ackMark, true
	t.add(t.ack)

	return t, nil
}

func newInputType(typ reflect.Type, name string) *inputType {
	scratch := reflect.New(typ)

	return &inputType{
		name: name, typ: typ, scratch: scratch.Elem(), scratchPtr: scratch.UnsafePointer(),
		nilBody: reflect.Zero(reflect.PointerTo(typ)).Interface(),
	}
}

// add makes the table find a type by a value of it and by a pointer to one.
func (t *inputTable) add(it *inputType) {
	t.byGo[it.typ] = inputRef{typ: it}
	t.byGo[reflect.PointerTo(it.typ)] = inputRef{typ: it, pointer: true}
}

// isCommand reports whether body is a value of a registered command type, or a pointer to one.
// Everything else stays in a tick that is run again after an abort: a signal, an acknowledgement,
// and what the shard refuses anyway.
func (t *inputTable) isCommand(body any) bool {
	ref, ok := t.byGo[reflect.TypeOf(body)]

	return ok && ref.typ.command
}

// durableInputs appends to dst the indexes of the inputs whose bodies are values of a command the
// game declared durable, or pointers to one, and returns it.
func (t *inputTable) durableInputs(dst []int, inputs []cardinal.Input) []int {
	if !t.durable {
		return dst
	}

	for i := range inputs {
		if ref, ok := t.byGo[reflect.TypeOf(inputs[i].Body)]; ok && ref.typ.durable {
			dst = append(dst, i)
		}
	}

	return dst
}

// appendInput appends one input to a record. A body of a type the shard has not registered is
// written as unknownType with no bytes; a nil pointer to a type it takes as a nil body. The shard
// refuses both, and a replay must hand it the same thing to refuse.
//
// It reports whether the body has to be checked before the record is made durable: see
// inputType.unbounded.
func (t *inputTable) appendInput(b []byte, in *cardinal.Input) ([]byte, bool) {
	ref, ok := t.byGo[reflect.TypeOf(in.Body)]
	if !ok {
		out, at := beginInput(b, string(in.Sender), in.Seq, unknownType)
		endInput(out, at, false)

		return out, false
	}

	b, at := beginInput(b, string(in.Sender), in.Seq, ref.typ.mark)

	if ref.typ.ack {
		var isNil bool

		b, isNil = appendAck(b, in.Body)
		endInput(b, at, isNil)

		return b, false
	}

	v := reflect.ValueOf(in.Body)

	switch {
	case !ref.pointer:
		ref.typ.scratch.Set(v)
		b = ref.typ.codec.Append(b, ref.typ.scratchPtr)
	case v.IsNil():
		endInput(b, at, true)

		return b, false
	default:
		b = ref.typ.codec.Append(b, v.UnsafePointer())
	}

	endInput(b, at, false)

	return b, ref.typ.unbounded
}

// appendAck appends the body of an acknowledgement, which arrives as the value or as a pointer to
// it. It reports a nil pointer, for which it appends nothing.
func appendAck(b []byte, body any) ([]byte, bool) {
	switch ack := body.(type) {
	case cardinal.OutboxAck:
		return wire.AppendOutboxAck(b, ack), false
	case *cardinal.OutboxAck:
		if ack != nil {
			return wire.AppendOutboxAck(b, *ack), false
		}
	}

	return b, true
}

// decode turns a record's inputs back into what the shard was given. The bodies are pointers into
// the table's pools: they are valid until the next call to decode.
//
// A body is decoded as stored bytes are: a string in it that is not valid UTF-8 comes back as the
// live tick saw it.
func (t *inputTable) decode(dst []cardinal.Input, raws []rawInput) ([]cardinal.Input, error) {
	for _, it := range t.touched {
		it.used = 0
	}

	t.touched = t.touched[:0]

	for i := range raws {
		raw := &raws[i]
		in := cardinal.Input{Sender: cardinal.Identity(raw.sender), Seq: raw.seq}

		it, ok := t.byID[raw.typeID]
		if raw.ack {
			it, ok = t.ack, true
		}

		switch {
		case !ok:
			// A type ID the shard does not have: the body's type was never registered, or a later
			// build removed it.
			in.Body = unknownBody{}
		case raw.isNil:
			in.Body = it.nilBody
		default:
			slot := t.take(it)
			if err := it.decodeBody(raw.body, slot.ptr); err != nil {
				return dst, fmt.Errorf("%w: input %d (%s): %w", ErrMalformedInput, i, it.name, err)
			}

			in.Body = slot.boxed
		}

		dst = append(dst, in)
	}

	return dst, nil
}

// decodeBody decodes the stored bytes of a body into the value of the type at p.
func (it *inputType) decodeBody(body []byte, p unsafe.Pointer) error {
	if !it.ack {
		return it.codec.DecodeStored(body, p)
	}

	ack, err := wire.DecodeOutboxAck(body)
	*(*cardinal.OutboxAck)(p) = ack

	return err
}

func (t *inputTable) take(it *inputType) pooledBody {
	if it.used == 0 {
		t.touched = append(t.touched, it)
	}

	if it.used == len(it.pool) {
		v := reflect.New(it.typ)
		it.pool = append(it.pool, pooledBody{ptr: v.UnsafePointer(), boxed: v.Interface()})
	}

	slot := it.pool[it.used]
	it.used++

	return slot
}

// own replaces the pooled bodies of inputs with copies that outlive the next decode: a body that
// was decoded into a pool becomes a value of its type. A nil pointer stays the nil pointer it was.
func (t *inputTable) own(inputs []cardinal.Input) []cardinal.Input {
	out := make([]cardinal.Input, len(inputs))

	for i, in := range inputs {
		out[i] = in

		ref, ok := t.byGo[reflect.TypeOf(in.Body)]
		if !ok || !ref.pointer {
			continue
		}

		if v := reflect.ValueOf(in.Body); !v.IsNil() {
			out[i].Body = v.Elem().Interface()
		}
	}

	return out
}

// verify decodes the bodies, in the record in payload, of the types whose values can nest without
// limit, and reports the first that does not decode.
func (t *inputTable) verify(payload []byte) error {
	e, err := decodeEntry(payload)
	if err != nil {
		return err
	}

	for i := range e.inputs {
		raw := &e.inputs[i]

		it, ok := t.byID[raw.typeID]
		if !ok || raw.ack || raw.isNil || !it.unbounded {
			continue
		}

		if err := it.codec.DecodeStored(raw.body, it.scratchPtr); err != nil {
			return fmt.Errorf("%w: tick %d input %d (%s): %w", ErrMalformedInput, e.tick, i, it.name, err)
		}
	}

	return nil
}
