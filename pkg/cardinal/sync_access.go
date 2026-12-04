package cardinal

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/argus-labs/world-engine/pkg/cardinal/internal/ecs"
	syncstate "github.com/argus-labs/world-engine/pkg/cardinal/sync"
	"github.com/argus-labs/world-engine/pkg/immutable"
	"github.com/kelindar/bitmap"
)

// syncGroup is an immutable snapshot of one entity's sync.Group. A membership change makes a new one.
type syncGroup struct {
	serial  uint64 // identity, for the policy key
	members map[string]struct{}
	mask    bitset // members who hold a slot
}

// syncList is a sync.Viewers or sync.Authorities as written.
type syncList struct {
	players []string
	groups  []EntityID
}

// resolvedList is a syncList with its players sorted and its group entities resolved.
type resolvedList struct {
	players []string
	groups  []*syncGroup // nil: entity does not exist or has no sync.Group
}

func (l resolvedList) has(player string) bool {
	if _, ok := slices.BinarySearch(l.players, player); ok {
		return true
	}

	for _, g := range l.groups {
		if g == nil {
			continue
		}

		if _, ok := g.members[player]; ok {
			return true
		}
	}

	return false
}

// The two access lists of a policy, in the order syncPolicy.src and syncPolicy.lists hold them.
const (
	viewerList    = iota // sync.Viewers
	authorityList        // sync.Authorities
)

// publicPolicyKey is the canonical interning key for a public entity with no Viewers or Authorities.
const publicPolicyKey = "-\x03-\x03"

// syncPolicy is one interned pair of access lists. Entities with equal lists share one, so
// "did access change?" is a pointer comparison.
type syncPolicy struct {
	key         string
	src         [2]*syncList    // each list as written; nil: the entity has no such component
	lists       [2]resolvedList // the same, resolved
	stale       bool            // a group it references changed: its entities resolve their lists again
	public      bool            // fast path: no sync.Viewers and no sync.Authorities
	singleOwner string          // fast path: no sync.Viewers, single authority player, no groups
	view        bitset          // slots named by viewers
	auth        bitset          // slots named by authorities
	entities    []uint32        // entity table indices whose current entry uses this policy
}

// words returns one word of "may view" and "has authority", indexed by slot.
func (p *syncPolicy) words(w int) (uint64, uint64) {
	if p.public {
		return ^uint64(0), 0
	}

	auth := p.auth.word(w)
	if p.src[viewerList] == nil {
		return ^uint64(0), auth // no sync.Viewers: every reader may view
	}

	return p.view.word(w) | auth, auth
}

// access is the definition, and the path for a player without a slot.
func (p *syncPolicy) access(player string) syncstate.Access {
	switch {
	case p.public:
		return syncstate.View
	case p.singleOwner != "":
		if player == p.singleOwner {
			return syncstate.Authority
		}

		return syncstate.View
	case p.lists[authorityList].has(player):
		return syncstate.Authority
	case p.src[viewerList] == nil || p.lists[viewerList].has(player):
		return syncstate.View
	}

	return syncstate.None
}

func (p *syncPolicy) bind(s int, player string) {
	if p.public {
		return
	}

	if p.singleOwner != "" {
		p.auth.put(s, player == p.singleOwner)
		return
	}

	p.view.put(s, p.lists[viewerList].has(player))
	p.auth.put(s, p.lists[authorityList].has(player))
}

func (l *syncList) groupIDs() []EntityID {
	if l == nil {
		return nil
	}

	return l.groups
}

// written reports whether a component as it is now equals what the policy was built from.
func (l *syncList) written(present bool, players immutable.Slice[string], groups immutable.Slice[EntityID]) bool {
	if l == nil || !present {
		return l == nil && !present
	}

	return sameSlice(l.players, players) && sameSlice(l.groups, groups)
}

func sameSlice[T comparable](a []T, b immutable.Slice[T]) bool {
	if len(a) != b.Len() {
		return false
	}

	for i, v := range a {
		if b.At(i) != v {
			return false
		}
	}

	return true
}

// accessLists are an entity's access components as read from the world.
type accessLists struct {
	hasViewers, hasAuthorities bool
	viewers                    syncstate.Viewers
	authorities                syncstate.Authorities
}

// sources returns the lists as written. nil: no such component.
func (l *accessLists) sources() [2]*syncList {
	var src [2]*syncList
	if l.hasViewers {
		src[viewerList] = &syncList{
			players: slices.Collect(l.viewers.Players.Values()),
			groups:  slices.Collect(l.viewers.Groups.Values()),
		}
	}

	if l.hasAuthorities {
		src[authorityList] = &syncList{
			players: slices.Collect(l.authorities.Players.Values()),
			groups:  slices.Collect(l.authorities.Groups.Values()),
		}
	}

	return src
}

// readLists reads an entity's access components and nothing else.
func readLists(w *World, n EntityID) accessLists {
	e := w.Entity(n)

	var lists accessLists
	if lists.hasViewers = e.Has[syncstate.Viewers](); lists.hasViewers {
		lists.viewers = e.Get[syncstate.Viewers]()
	}

	if lists.hasAuthorities = e.Has[syncstate.Authorities](); lists.hasAuthorities {
		lists.authorities = e.Get[syncstate.Authorities]()
	}

	return lists
}

// policyOf returns the policy for an entity's lists. Public and single-owner policies use fast
// paths without building keys or cloning slices. Other lists are resolved again only when they
// differ from the old policy's as written, or a group that policy references changed.
func (p *syncPublisher) policyOf(lists accessLists, old *syncEntry) *syncPolicy {
	if !lists.hasViewers && !lists.hasAuthorities {
		return p.publicPol()
	}

	if !lists.hasViewers && lists.hasAuthorities &&
		lists.authorities.Players.Len() == 1 && lists.authorities.Groups.Len() == 0 {
		if owner := lists.authorities.Players.At(0); owner != "" {
			return p.singleOwnerPol(owner)
		}
	}

	if old != nil && !old.policy.stale {
		src := old.policy.src
		if src[viewerList].written(lists.hasViewers, lists.viewers.Players, lists.viewers.Groups) &&
			src[authorityList].written(lists.hasAuthorities, lists.authorities.Players, lists.authorities.Groups) {
			return old.policy
		}
	}

	return p.intern(lists.sources())
}

func (p *syncPublisher) publicPol() *syncPolicy {
	if p.publicPolicy != nil {
		return p.publicPolicy
	}

	pol := &syncPolicy{key: publicPolicyKey, public: true}
	p.policies[publicPolicyKey] = pol
	p.publicPolicy = pol

	return pol
}

func (p *syncPublisher) singleOwnerPol(owner string) *syncPolicy {
	if pol := p.ownerPolicies[owner]; pol != nil {
		return pol
	}

	key := "-\x03" + owner + "\x00\x01\x03"
	players := []string{owner}
	pol := &syncPolicy{
		key:         key,
		src:         [2]*syncList{nil, {players: players}},
		lists:       [2]resolvedList{{}, {players: players}},
		singleOwner: owner,
	}

	if s, ok := p.roster.slotOf[owner]; ok {
		pol.auth.put(s, true)
	}

	p.policies[key] = pol
	p.ownerPolicies[owner] = pol

	return pol
}

// intern returns the policy for a pair of lists as written, resolved against today's groups.
// Its key is both lists as written plus the identity of each group they resolve to.
func (p *syncPublisher) intern(src [2]*syncList) *syncPolicy {
	var (
		key   strings.Builder
		lists [2]resolvedList
	)

	for i, l := range src {
		lists[i] = l.resolve(p.groups)
		writeKey(&key, l, lists[i])
	}

	if pol := p.policies[key.String()]; pol != nil {
		pol.stale = false // the key says its groups are today's
		return pol
	}

	pol := &syncPolicy{key: key.String(), src: src, lists: lists}
	p.mask(&pol.view, src[viewerList], lists[viewerList])
	p.mask(&pol.auth, src[authorityList], lists[authorityList])
	p.policies[pol.key] = pol

	return pol
}

// resolve sorts a list's players and resolves its group entity IDs against groups, where an
// entity ID without a sync.Group has no members.
func (l *syncList) resolve(groups map[EntityID]*syncGroup) resolvedList {
	var out resolvedList
	if l == nil {
		return out
	}

	out.players = slices.Sorted(slices.Values(l.players))
	for _, gid := range l.groups {
		out.groups = append(out.groups, groups[gid])
	}

	return out
}

// writeKey writes a list's part of a policy key: the list as written, and the identity of each
// group it resolved to.
func writeKey(key *strings.Builder, l *syncList, resolved resolvedList) {
	if l == nil {
		key.WriteString("-\x03")
		return
	}

	for _, player := range l.players {
		key.WriteString(player)
		key.WriteByte('\x00')
	}

	key.WriteByte('\x01')

	for j, gid := range l.groups {
		key.WriteString(strconv.FormatUint(uint64(gid), 36))
		key.WriteByte('\x02')

		if g := resolved.groups[j]; g != nil {
			key.WriteString(strconv.FormatUint(g.serial, 36))
		}

		key.WriteByte('\x00')
	}

	key.WriteByte('\x03')
}

// mask sets the slot bit of every seated reader a list names, directly or through a group.
func (p *syncPublisher) mask(bits *bitset, l *syncList, resolved resolvedList) {
	if l == nil {
		return
	}

	for _, player := range l.players {
		if s, ok := p.roster.slotOf[player]; ok {
			bits.put(s, true)
		}
	}

	for _, g := range resolved.groups {
		if g != nil {
			bits.or(g.mask)
		}
	}
}

// refreshGroups updates group snapshots for dirty group entities in O(dirty groups), falling back
// to a scan only after a world reset or restore. An unchanged group keeps its pointer, so policies
// referencing it stay current. Only entities of policies referencing a replaced group are rechecked.
func (p *syncPublisher) refreshGroups(w *World) {
	if !p.groupsReset && len(p.dirtyGroups) == 0 {
		return
	}

	if p.groupsReset {
		p.reloadAllGroups(w)
	} else {
		p.refreshDirtyGroups(w)
	}

	p.invalidateStalePolicies()
}

func (p *syncPublisher) reloadAllGroups(w *World) {
	p.groupsReset = false
	clear(p.dirtyGroups)

	next := map[EntityID]*syncGroup{}

	var mask bitmap.Bitmap
	mask.Set(p.group)

	err := w.world.IterEntities(mask, ecs.MatchContains, func(n EntityID) bool {
		next[n] = p.snapshot(p.groups[n], readGroupMembers(w.Entity(n).Get[syncstate.Group]()))
		return true
	})
	if err != nil {
		panic(err)
	}

	p.groups = next
}

func (p *syncPublisher) refreshDirtyGroups(w *World) {
	gids := slices.Sorted(maps.Keys(p.dirtyGroups))
	clear(p.dirtyGroups)

	for _, gid := range gids {
		e := w.Entity(gid)
		if !e.Alive() || !e.Has[syncstate.Group]() {
			delete(p.groups, gid)
			continue
		}

		p.groups[gid] = p.snapshot(p.groups[gid], readGroupMembers(e.Get[syncstate.Group]()))
	}
}

func (p *syncPublisher) invalidateStalePolicies() {
	for _, pol := range p.policies {
		if pol.public || pol.singleOwner != "" {
			continue
		}

		for i, l := range pol.src {
			for j, gid := range l.groupIDs() {
				pol.stale = pol.stale || p.groups[gid] != pol.lists[i].groups[j]
			}
		}

		if pol.stale {
			for _, idx := range pol.entities {
				p.dirty.add(idx)
			}
		}
	}
}

func readGroupMembers(g syncstate.Group) map[string]struct{} {
	members := make(map[string]struct{}, g.Players.Len())
	for player := range g.Players.Values() {
		members[player] = struct{}{}
	}

	return members
}

// snapshot returns old if its members are unchanged, else a new snapshot with its own identity.
func (p *syncPublisher) snapshot(old *syncGroup, members map[string]struct{}) *syncGroup {
	if old != nil && maps.Equal(old.members, members) {
		return old
	}

	p.serial++

	g := &syncGroup{serial: p.serial, members: members}
	for player := range members {
		if s, ok := p.roster.slotOf[player]; ok {
			g.mask.put(s, true)
		}
	}

	return g
}

// access answers for any player: two bit tests with a slot, the lists without one.
func (p *syncPublisher) access(pol *syncPolicy, player string) syncstate.Access {
	if pol == nil {
		return syncstate.None
	}

	if pol.public {
		return syncstate.View
	}

	s, ok := p.roster.slotOf[player]
	if !ok {
		return pol.access(player)
	}

	hold, auth := pol.words(s >> 6)
	switch bit := uint64(1) << (s & 63); {
	case auth&bit != 0:
		return syncstate.Authority
	case hold&bit != 0:
		return syncstate.View
	}

	return syncstate.None
}

// liveAuthority lists, in ascending order, the lifetimes of the synced entities that player has
// authority over in the world as it is now. Group entities are looked up directly by ID.
func liveAuthority(w *World, player string) []syncstate.ID {
	var (
		held []EntityID
		mask bitmap.Bitmap
	)
	mask.Set(w.sync.marker)
	mask.Set(w.sync.authorities)

	err := w.world.IterEntities(mask, ecs.MatchContains, func(n EntityID) bool {
		held = append(held, n)
		return true
	})
	if err != nil {
		panic(err)
	}

	slices.Sort(held)

	var (
		out        []syncstate.ID
		groupCache map[EntityID]bool
	)

	inGroup := func(gid EntityID) bool {
		if member, cached := groupCache[gid]; cached {
			return member
		}

		e := w.Entity(gid)
		member := e.Alive() && e.Has[syncstate.Group]() && immutable.Contains(e.Get[syncstate.Group]().Players, player)

		if groupCache == nil {
			groupCache = map[EntityID]bool{}
		}

		groupCache[gid] = member

		return member
	}

	for _, n := range held {
		auth := w.Entity(n).Get[syncstate.Authorities]()
		if immutable.Contains(auth.Players, player) {
			out = append(out, w.Entity(n).SyncID())
			continue
		}

		for gid := range auth.Groups.Values() {
			if inGroup(gid) {
				out = append(out, w.Entity(n).SyncID())
				break
			}
		}
	}

	return out
}
