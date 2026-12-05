package journal

import (
	"errors"
	"fmt"
	"reflect"
	"unsafe"

	"github.com/argus-labs/world-engine/pkg/next/cardinal"
	"github.com/argus-labs/world-engine/pkg/next/cardinal/wire"
)

// ErrMalformedInput reports an input body that its wire codec will not decode again: a string
// that is not valid UTF-8, or a value nested deeper than the codec follows. A tick that ran such
// an input cannot be replayed, so the journal refuses to make it durable.
var ErrMalformedInput = errors.New("journal: an input body does not decode")

// unknownBody stands in, when a record is replayed, for an input whose body was of a type the
// shard had not registered. The shard refuses it the way it refused the original.
type unknownBody struct{}

// inputType is one type a shard takes as input: a command, or an External signal.
type inputType struct {
	id      uint32
	name    string
	codec   *wire.RowCodec
	typ     reflect.Type
	command bool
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
	// touched lists the types whose pools the last decode drew on.
	touched []*inputType
}

// newInputTable finds, in the catalog, the codec of every type the shard takes as input.
func newInputTable(schema []cardinal.SchemaEntry, catalog *wire.Catalog) (*inputTable, error) {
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

		scratch := reflect.New(entry.Type)
		it := &inputType{
			id: bound.ID, name: entry.Name, codec: bound.Codec, typ: entry.Type, command: command,
			scratch: scratch.Elem(), scratchPtr: scratch.UnsafePointer(),
			nilBody: reflect.Zero(reflect.PointerTo(entry.Type)).Interface(),
		}

		t.byGo[entry.Type] = inputRef{typ: it}
		t.byGo[reflect.PointerTo(entry.Type)] = inputRef{typ: it, pointer: true}
		t.byID[bound.ID] = it
	}

	return t, nil
}

// isCommand reports whether body is a value of a registered command type, or a pointer to one.
func (t *inputTable) isCommand(body any) bool {
	ref, ok := t.byGo[reflect.TypeOf(body)]

	return ok && ref.typ.command
}

// appendInput appends one input to a record. A body of a type the shard has not registered is
// written with type ID zero and no bytes; a nil pointer to a registered type as a nil body. The
// shard refuses both, and a replay must hand it the same thing to refuse.
func (t *inputTable) appendInput(b []byte, in *cardinal.Input) []byte {
	ref, ok := t.byGo[reflect.TypeOf(in.Body)]
	if !ok {
		out, at := beginInput(b, string(in.Sender), in.Seq, 0)
		endInput(out, at, false)

		return out
	}

	b, at := beginInput(b, string(in.Sender), in.Seq, ref.typ.id)
	v := reflect.ValueOf(in.Body)

	switch {
	case !ref.pointer:
		ref.typ.scratch.Set(v)
		b = ref.typ.codec.Append(b, ref.typ.scratchPtr)
	case v.IsNil():
		endInput(b, at, true)

		return b
	default:
		b = ref.typ.codec.Append(b, v.UnsafePointer())
	}

	endInput(b, at, false)

	return b
}

// decode turns a record's inputs back into what the shard was given. The bodies are pointers into
// the table's pools: they are valid until the next call to decode.
func (t *inputTable) decode(dst []cardinal.Input, raws []rawInput) ([]cardinal.Input, error) {
	for _, it := range t.touched {
		it.used = 0
	}

	t.touched = t.touched[:0]

	for i := range raws {
		raw := &raws[i]
		in := cardinal.Input{Sender: cardinal.Identity(raw.sender), Seq: raw.seq}

		it, ok := t.byID[raw.typeID]

		switch {
		case !ok:
			// A type ID the shard does not have: the body's type was never registered, or a later
			// build removed it.
			in.Body = unknownBody{}
		case raw.isNil:
			in.Body = it.nilBody
		default:
			slot := t.take(it)
			if err := it.codec.Decode(raw.body, slot.ptr); err != nil {
				return dst, fmt.Errorf("%w: input %d (%s): %w", ErrMalformedInput, i, it.name, err)
			}

			in.Body = slot.boxed
		}

		dst = append(dst, in)
	}

	return dst, nil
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

// own replaces the pooled bodies of inputs with copies that outlive the next decode.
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

// verify decodes every input body of the record in payload and reports the first that fails.
func (t *inputTable) verify(payload []byte) error {
	e, err := decodeEntry(payload)
	if err != nil {
		return err
	}

	for i := range e.inputs {
		raw := &e.inputs[i]

		it, ok := t.byID[raw.typeID]
		if !ok || raw.isNil {
			continue
		}

		if err := it.codec.Decode(raw.body, it.scratchPtr); err != nil {
			return fmt.Errorf("%w: tick %d input %d (%s): %w", ErrMalformedInput, e.tick, i, it.name, err)
		}
	}

	return nil
}
