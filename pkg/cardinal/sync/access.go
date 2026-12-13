package sync

import (
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/command"
	"github.com/argus-labs/world-engine/pkg/cardinal/internal/ecs"
	"github.com/argus-labs/world-engine/pkg/immutable"
)

// Group is a set of players held on an entity of its own. Update it in place: one membership
// change applies to every entity whose Viewers or Authorities reference this entity's ID. Groups
// are ordinary world state, snapshotted and restored with it, and are never sent to clients.
// An entity ID that does not exist or has no Group component has no members.
type Group struct {
	Players immutable.Slice[string]
}

func (Group) Name() string { return "sync_group" }

// Viewers narrows who may read a synced entity to the listed players, the members of the listed
// group entities, and its Authorities. Without the component every admitted player may read the
// entity. An empty Viewers leaves it visible to its Authorities only.
type Viewers struct {
	Players immutable.Slice[string]
	Groups  immutable.Slice[ecs.EntityID]
}

func (Viewers) Name() string { return "sync_viewers" }

// Authorities lists who may send commands that target a synced entity, named the same way as
// Viewers. They can always read it too. Without the component nobody can target the entity.
type Authorities struct {
	Players immutable.Slice[string]
	Groups  immutable.Slice[ecs.EntityID]
}

func (Authorities) Name() string { return "sync_authorities" }

// Target makes a command act on one entity lifetime. Embed it in the command. Cardinal admits the
// command only when the sender has authority over that lifetime as the server last published it,
// and the handler reads the verified entity through CommandContext.Target. Clients fill it from
// the synced view they act on.
//
// Target embeds cardinal.Idempotent so targeted commands are retry-safe via CommandID.
type Target struct {
	command.Idempotent

	TargetSession     string
	TargetEntity      uint64
	TargetIncarnation uint64
}

// SyncTarget returns the lifetime the command targets.
func (t Target) SyncTarget() ID {
	return ID{Session: t.TargetSession, Entity: t.TargetEntity, Incarnation: t.TargetIncarnation}
}

// TargetOf returns a Target for one entity lifetime.
func TargetOf(id ID) Target {
	return Target{TargetSession: id.Session, TargetEntity: id.Entity, TargetIncarnation: id.Incarnation}
}
