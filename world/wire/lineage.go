package wire

import (
	"fmt"
	"slices"
)

// descendsFrom reports, as a nil error, that data written under old still means the same thing
// under l: l was reached from old by Update alone. Every type ID old knows is the same type in l
// or is retired there, every field number is a field of the same wire type, perhaps with its
// integers widened, or is reserved, and nothing old had given up is in use again. Names do not
// matter: a rename keeps the number.
func (l *Lock) descendsFrom(old *Lock) error {
	if old.Epoch > l.Epoch {
		return fmt.Errorf("it was written at protocol epoch %d, and this build is at epoch %d", old.Epoch, l.Epoch)
	}

	byID := make(map[uint32]*Type, len(l.Types))

	for i := range l.Types {
		if t := &l.Types[i]; t.Kind.Registered() {
			byID[t.ID] = t
		}
	}

	retired := func(id uint32) bool {
		return slices.ContainsFunc(l.Retired, func(r Retired) bool { return r.ID == id })
	}

	for _, r := range old.Retired {
		if !retired(r.ID) {
			return fmt.Errorf("type ID %d (%s) was retired and is not retired in this build's lock", r.ID, r.Name)
		}
	}

	lineage := lineage{old: old, now: l, same: make(map[[2]string]struct{})}

	for i := range old.Types {
		was := &old.Types[i]
		if !was.Kind.Registered() {
			continue
		}

		now, ok := byID[was.ID]

		switch {
		case !ok && retired(was.ID):
			continue
		case !ok:
			return fmt.Errorf("type ID %d (%s) is not in this build's lock", was.ID, was.Name)
		case now.Kind != was.Kind:
			return fmt.Errorf(
				"type ID %d was the %s %s and is the %s %s",
				was.ID,
				was.Kind,
				was.Name,
				now.Kind,
				now.Name,
			)
		}

		if err := lineage.sameType(was, now); err != nil {
			return err
		}
	}

	return nil
}

// lineage compares the types of two locks of which one should descend from the other.
type lineage struct {
	old, now *Lock
	// same holds the pairs of type names already compared, or being compared: a type may hold
	// itself through a slice or a map.
	same map[[2]string]struct{}
}

func (c *lineage) sameType(was, now *Type) error {
	pair := [2]string{was.Name, now.Name}
	if _, done := c.same[pair]; done {
		return nil
	}

	c.same[pair] = struct{}{}

	reserved := func(number uint32) bool {
		return slices.ContainsFunc(now.Reserved, func(r Reserved) bool { return r.Number == number })
	}

	for _, r := range was.Reserved {
		if !reserved(r.Number) {
			return fmt.Errorf(
				"field %d of %s was reserved and is not reserved in this build's lock",
				r.Number,
				was.Name,
			)
		}
	}

	for _, wf := range was.Fields {
		i := slices.IndexFunc(now.Fields, func(f Field) bool { return f.Number == wf.Number })

		switch {
		case i < 0 && reserved(wf.Number):
			continue
		case i < 0:
			return fmt.Errorf("field %d of %s (%s) is not in this build's lock", wf.Number, was.Name, wf.Name)
		}

		if nf := now.Fields[i]; !c.sameRef(wf.Type, nf.Type) {
			return fmt.Errorf("field %d of %s was %s %s and is %s %s",
				wf.Number, was.Name, wf.Name, wf.Type, nf.Name, nf.Type)
		}
	}

	return nil
}

// sameRef reports whether two field types are the same on the wire, and every integer of now at
// least as wide as the one it was: every value written fits. Structs are compared by what they
// hold and not by name, so a renamed struct is the same struct.
func (c *lineage) sameRef(was, now TypeRef) bool {
	if was.Kind != now.Kind || was.Len != now.Len || was.intWidth() > now.intWidth() {
		return false
	}

	if was.Kind == RefStruct {
		wt, ok := c.old.Type(was.Name)
		if !ok {
			return false
		}

		nt, ok := c.now.Type(now.Name)

		return ok && c.sameType(wt, nt) == nil
	}

	if (was.Key == nil) != (now.Key == nil) || (was.Elem == nil) != (now.Elem == nil) {
		return false
	}

	if was.Key != nil && !c.sameRef(*was.Key, *now.Key) {
		return false
	}

	return was.Elem == nil || c.sameRef(*was.Elem, *now.Elem)
}
