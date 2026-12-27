package store

import (
	"errors"
	"fmt"

	"forkmount/internal/fs"
)

// Diff is what a branch has changed since it was made, or since it was last merged.
func (v *Volume) Diff(b *Branch) []fs.Difference { return fs.Diff(b.Merged, b.Head()) }

// Merged is what came of a merge.
type Merged struct {
	Done      bool            `json:"done"`
	Version   uint64          `json:"version,omitempty"`
	Changes   []fs.Difference `json:"changes"`
	Conflicts []fs.Conflict   `json:"conflicts"`
}

var errConflicts = errors.New("both sides changed the same")

// Merge brings what a branch changed since it was made, or last merged, into the branch it was made from, as one change: a machine that
// uses that one sees all of it or nothing. With conflicts nothing happens, unless the branch is to win them.
func (v *Volume) Merge(b, into *Branch, prefer bool) (Merged, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.moving()
	if b.Of != into.ID {
		return Merged{}, fmt.Errorf("branch %d was not made from branch %d", b.ID, into.ID)
	}
	if b.gone || into.gone {
		return Merged{}, ErrNoBranch
	}
	was := into.Head()
	r := &record{kind: recMerge, branch: into.ID, other: b.ID, all: prefer, now: v.now()}
	m := Merged{Conflicts: []fs.Conflict{}, Changes: []fs.Difference{}}
	_, conflicts := fs.Merge(b.Merged, was, b.Head(), prefer, r.now, v.lastData+1)
	m.Conflicts = append(m.Conflicts, conflicts...)
	if err := v.take(r); errors.Is(err, errConflicts) {
		return m, nil
	} else if err != nil {
		return Merged{}, err
	}
	m.Done, m.Version, m.Changes = true, into.Head().Version, append(m.Changes, fs.Diff(was, into.Head())...)
	return m, nil
}

func (v *Volume) stepMerge(r *record) error {
	b, into := v.branches[r.other], v.branches[r.branch]
	if b == nil || into == nil {
		return ErrNoBranch
	}
	next, _ := fs.Merge(b.Merged, into.Head(), b.Head(), r.all, r.now, v.lastData+1)
	if next == nil {
		return errConflicts
	}
	v.lastData++
	// From now on the branch's changes are those since this merge.
	b.Merged = b.Head()
	v.publish(into, next)
	return nil
}

// Machines are those that have a session in a branch. A session that waits for a machine of a group has none yet.
func (v *Volume) Machines(b *Branch) []string {
	out := []string{}
	b.Head().Sessions.All(func(_ fs.SessionID, s *fs.Session) bool {
		if s.Machine != "" {
			out = append(out, s.Machine)
		}
		return true
	})
	return out
}

// Kept are the versions that a hold has now.
func (v *Volume) Kept(h *Hold) []uint64 {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]uint64{}, h.Versions()...)
}
