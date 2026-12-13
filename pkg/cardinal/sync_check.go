//go:build !release

package cardinal

import (
	"github.com/argus-labs/world-engine/pkg/assert"
)

// check asserts, at the end of every tick in development builds, that the publisher's derived
// state equals what it is derived from: every seated reader's slot bits equal the list test,
// each policy lists exactly the entities whose entries use it, fast-path caches match policies,
// and each entry's components are in ascending index order.
func (p *syncPublisher) check() {
	indexed := 0

	if p.publicPolicy != nil {
		assert.That(p.policies[p.publicPolicy.key] == p.publicPolicy && p.publicPolicy.public,
			"cached public policy missing from policies table")
	}

	for owner, pol := range p.ownerPolicies {
		assert.That(p.policies[pol.key] == pol && pol.singleOwner == owner,
			"cached single-owner policy for %q out of sync with policies table", owner)
	}

	for key, pol := range p.policies {
		assert.That(len(pol.entities) > 0 && !pol.stale && pol.key == key,
			"sync policy %q kept with %d entities, stale=%v", key, len(pol.entities), pol.stale)

		indexed += len(pol.entities)
		for _, idx := range pol.entities {
			assert.That(p.entryAt(idx) != nil && p.entryAt(idx).policy == pol,
				"sync policy %q lists entity index %d, which does not use it", key, idx)
		}

		p.forSeated(func(slot int, player string) {
			view, auth := pol.lists[viewerList].has(player), pol.lists[authorityList].has(player)
			assert.That(
				pol.view.has(slot) == view && pol.auth.has(slot) == auth,
				"sync policy %q has the wrong bits for %s in slot %d",
				key,
				player,
				slot,
			)
		})
	}

	for gid, g := range p.groups {
		p.forSeated(func(slot int, player string) {
			_, member := g.members[player]
			assert.That(
				g.mask.has(slot) == member,
				"sync group entity %d has the wrong bit for %s in slot %d",
				gid,
				player,
				slot,
			)
		})
	}

	published := 0

	for n, e := range p.entries {
		if e == nil {
			continue
		}

		published++

		for i := 1; i < len(e.values); i++ {
			assert.That(e.values[i-1].Component < e.values[i].Component,
				"sync entity %d lists component %d after %d; patches need ascending indexes",
				n, e.values[i].Component, e.values[i-1].Component)
		}
	}

	assert.That(indexed == published, "sync policies list %d entities, %d are published", indexed, published)

	for slot, r := range p.roster.readers {
		assert.That(
			(r.player != "") == p.roster.live.has(slot) && (r.player == "" || p.roster.slotOf[r.player] == slot),
			"sync slot %d holds %q, open=%v",
			slot,
			r.player,
			p.roster.live.has(slot),
		)
	}
}

func (p *syncPublisher) forSeated(fn func(slot int, player string)) {
	for slot, r := range p.roster.readers {
		if r.player != "" {
			fn(slot, r.player)
		}
	}
}
