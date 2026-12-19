package world

import (
	"fmt"
	"reflect"
	"slices"
	"unsafe"

	"github.com/argus-labs/world-engine/world/msgpack"
)

const smallTargetDedupThreshold = 32

type eventEntry struct {
	ambiguous bool
	emit      func(w *World, target Identity, payload any, broadcast bool)
}

// SetBroadcastTargets configures a provider returning the recipient identities for [Event.Broadcast]
// and [Emit]. When non-nil, broadcast events are delivered to each unique non-empty identity
// returned by fn in exact per-tick OrderIdx order instead of all connected sessions. Passing nil
// restores the default all-session broadcast behavior.
func (r *Registry) SetBroadcastTargets(fn func() []Identity) {
	r.w.broadcastTargets = fn
}

// Emit encodes and broadcasts payload using the [Event] registered for its concrete Go type (value
// T or pointer *T). When [Registry.SetBroadcastTargets] is configured, payload is delivered to each
// unique non-empty target returned by that callback; otherwise it broadcasts to all connected
// sessions. Nil payloads (including typed nil pointers) are ignored.
//
// Panics if ctx is nil, if called outside a writable tick, Do, or restore context, or if payload's
// type was not registered with [NewEvent] (or was registered under multiple wire names).
func Emit(ctx *Context, payload any) {
	if ctx == nil || ctx.w == nil {
		panic("world: Emit called with nil Context")
	}

	if payload == nil {
		return
	}

	w := ctx.w
	w.checkWritable("Emit")

	entry := w.lookupEventEntry(payload)
	entry.emit(w, HostIdentity, payload, true)
}

// EmitTo encodes and unicasts payload to target using the [Event] registered for its concrete Go
// type (value T or pointer *T). Empty targets ([HostIdentity]) and nil payloads (including typed
// nil pointers) are ignored.
//
// Panics if ctx is nil, if called outside a writable tick, Do, or restore context, or if payload's
// type was not registered with [NewEvent] (or was registered under multiple wire names).
func EmitTo(ctx *Context, target Identity, payload any) {
	if ctx == nil || ctx.w == nil {
		panic("world: EmitTo called with nil Context")
	}

	if target == HostIdentity || payload == nil {
		return
	}

	w := ctx.w
	w.checkWritable("EmitTo")

	entry := w.lookupEventEntry(payload)
	entry.emit(w, target, payload, false)
}

// EmitCount returns the total number of [EmittedEvent] entries emitted so far during the current
// tick. Callers can snapshot EmitCount before and after a sequence of [EmitTo] or [Event.To] calls
// (for example, between resync begin and end markers) to obtain the exact enclosed event count.
func (c *Context) EmitCount() uint32 {
	return c.w.eventOrder
}

// SuppressFurtherEmits silences all subsequent event emissions ([Event.Broadcast], [Event.To],
// [Emit], and [EmitTo]) for the remainder of the current tick, including any [Registry.OnReset] or
// [Resetter.OnReset] hooks. Suppression clears automatically at the start of the next tick.
func (c *Context) SuppressFurtherEmits() {
	c.w.checkWritable("Context.SuppressFurtherEmits")
	c.w.emitsSuppressed = true
}

// EmitsSuppressed reports whether [Context.SuppressFurtherEmits] is active for the current tick.
func (c *Context) EmitsSuppressed() bool {
	return c.w.emitsSuppressed
}

func (w *World) registerEventEntry(
	vt reflect.Type,
	emit func(w *World, target Identity, payload any, broadcast bool),
) {
	pt := reflect.PointerTo(vt)

	if existing, dup := w.eventByType[vt]; dup {
		existing.ambiguous = true
		return
	}

	entry := &eventEntry{emit: emit}
	w.eventByType[vt] = entry
	w.eventByType[pt] = entry
}

func (w *World) lookupEventEntry(payload any) *eventEntry {
	t := reflect.TypeOf(payload)

	entry, ok := w.eventByType[t]
	if !ok {
		panic(fmt.Sprintf("world: unregistered event type %T", payload))
	}

	if entry.ambiguous {
		panic(fmt.Sprintf(
			"world: event type %T is registered under multiple wire names; use typed Event handle",
			payload,
		))
	}

	return entry
}

func (w *World) emitBroadcastPtr(name string, typeID uint32, coder *msgpack.Coder, ptr unsafe.Pointer) {
	w.checkWritable("Event.Emit")

	if w.emitsSuppressed {
		return
	}

	if w.broadcastTargets == nil {
		payload := w.encodeEventPayload(coder, ptr)
		w.appendEmittedEvent(typeID, name, HostIdentity, payload)

		return
	}

	targets := w.broadcastTargets()
	if len(targets) == 0 {
		return
	}

	w.appendBroadcastTargets(name, typeID, coder, ptr, targets)
}

func (w *World) emitToPtr(name string, typeID uint32, coder *msgpack.Coder, target Identity, ptr unsafe.Pointer) {
	if target == HostIdentity {
		return
	}

	w.checkWritable("Event.Emit")

	if w.emitsSuppressed {
		return
	}

	payload := w.encodeEventPayload(coder, ptr)
	w.appendEmittedEvent(typeID, name, target, payload)
}

func (w *World) appendBroadcastTargets(
	name string,
	typeID uint32,
	coder *msgpack.Coder,
	ptr unsafe.Pointer,
	targets []Identity,
) {
	if len(targets) <= smallTargetDedupThreshold {
		w.appendBroadcastTargetsLinear(name, typeID, coder, ptr, targets)
		return
	}

	w.appendBroadcastTargetsMap(name, typeID, coder, ptr, targets)
}

func (w *World) appendBroadcastTargetsLinear(
	name string,
	typeID uint32,
	coder *msgpack.Coder,
	ptr unsafe.Pointer,
	targets []Identity,
) {
	var payload []byte

	encoded := false

	for i, id := range targets {
		if id == HostIdentity || slices.Contains(targets[:i], id) {
			continue
		}

		if !encoded {
			payload = w.encodeEventPayload(coder, ptr)
			encoded = true
		}

		w.appendEmittedEvent(typeID, name, id, payload)
	}
}

func (w *World) appendBroadcastTargetsMap(
	name string,
	typeID uint32,
	coder *msgpack.Coder,
	ptr unsafe.Pointer,
	targets []Identity,
) {
	if w.seenTargets == nil {
		w.seenTargets = make(map[Identity]struct{}, len(targets))
	} else {
		clear(w.seenTargets)
	}

	var payload []byte

	encoded := false

	for _, id := range targets {
		if id == HostIdentity {
			continue
		}

		if _, dup := w.seenTargets[id]; dup {
			continue
		}

		w.seenTargets[id] = struct{}{}

		if !encoded {
			payload = w.encodeEventPayload(coder, ptr)
			encoded = true
		}

		w.appendEmittedEvent(typeID, name, id, payload)
	}
}

func (w *World) encodeEventPayload(coder *msgpack.Coder, ptr unsafe.Pointer) []byte {
	start := len(w.eventPayloadBuf)
	w.eventPayloadBuf = coder.Append(w.eventPayloadBuf, ptr)

	return w.eventPayloadBuf[start:len(w.eventPayloadBuf):len(w.eventPayloadBuf)]
}

func (w *World) appendEmittedEvent(typeID uint32, name string, target Identity, payload []byte) {
	idx := w.eventOrder
	w.eventOrder++

	w.events = append(w.events, EmittedEvent{
		OrderIdx: idx,
		TypeID:   typeID,
		Name:     name,
		Target:   target,
		Payload:  payload,
	})
}
