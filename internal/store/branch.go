package store

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"time"

	"forkmount/internal/fs"
)

// step takes one step of the volume other than a change, with mu held. It is the same for a step that is new and for
// one that is read from the log, so it looks at nothing but the volume and the record.
func (v *Volume) step(r *record) error {
	switch r.kind {
	case recBranch:
		return v.stepBranch(r)
	case recAttach:
		return v.stepAttach(r)
	case recDetach:
		b := v.branches[r.branch]
		if b == nil {
			return ErrNoBranch
		}
		v.publish(b, fs.Detach(b.Head(), r.session))
	case recHold:
		b := v.branches[r.branch]
		if b == nil {
			return ErrNoBranch
		}
		h := &Hold{ID: r.other, Branch: r.branch, Session: r.session, Machine: r.machine, At: time.Unix(0, r.now), Open: true,
			states: map[uint64]*fs.State{}, head: b.Head().Version}
		for version := r.version; version <= b.Head().Version; version++ {
			if s := v.at(b, version); s != nil {
				h.states[version] = s
			}
		}
		if h.states[r.version] == nil {
			return ErrNoVersion
		}
		v.holds[h.ID] = h
		v.lastID = max(v.lastID, h.ID)
	case recKeep:
		if h := v.holds[r.other]; h != nil {
			h.Open = false
			for version := range h.states {
				if !slices.Contains(r.list, version) {
					delete(h.states, version)
				}
			}
		}
	case recForget:
		delete(v.holds, r.other)
	case recRemove:
		if b := v.branches[r.branch]; b != nil {
			b.gone = true
			delete(v.branches, r.branch)
			for id, h := range v.holds {
				if h.Branch == r.branch {
					delete(v.holds, id)
				}
			}
			for from, to := range v.starts {
				if to.Branch == r.branch || from.Branch == r.branch {
					delete(v.starts, from)
				}
			}
			close(b.wake)
			b.wake = make(chan struct{})
		}
	case recEpoch:
		e := epoch{}
		for _, b := range v.branches {
			e[b.ID] = b.Head().Version
		}
		v.epochs = append(v.epochs, e)
		v.boot = r.name
	case recMerge:
		return v.stepMerge(r)
	}
	return nil
}

// take checks a step by taking it, and writes it down. It is called with mu held.
func (v *Volume) take(r *record) error {
	if v.failed != nil {
		return v.failed
	}
	if err := v.step(r); err != nil {
		return err
	}
	return v.commit(r)
}

func (v *Volume) stepBranch(r *record) error {
	var base *fs.State
	if r.other == 0 {
		base = fs.New(r.now)
	} else {
		of := v.branches[r.other]
		if of == nil {
			return ErrNoBranch
		}
		if base = v.at(of, r.version); base == nil {
			return ErrNoVersion
		}
	}
	if r.name != "" && v.named(r.name) != nil {
		return ErrTaken
	}
	b := &Branch{ID: r.branch, Name: r.name, Of: r.other, Base: base, Merged: base, Made: time.Unix(0, r.now), Machine: r.machine, wake: make(chan struct{})}
	head := base
	switch {
	case r.all:
		// A branch for a group: each session waits for the machine that is started from its machine's point.
		var ids []fs.SessionID
		base.Sessions.All(func(id fs.SessionID, s *fs.Session) bool { ids = append(ids, id); return true })
		for _, id := range ids {
			head = fs.Attach(head, id, "", nil)
		}
	case r.session != "":
		head = fs.Attach(fs.Alone(base, r.session), r.session, r.machine, nil)
		v.starts[started{Place{r.other, r.session}, r.machine}] = Place{b.ID, r.session}
	}
	b.head.Store(head)
	v.branches[b.ID] = b
	v.lastID = max(v.lastID, b.ID)
	return nil
}

func (v *Volume) stepAttach(r *record) error {
	b := v.branches[r.branch]
	if b == nil {
		return ErrNoBranch
	}
	var as *fs.Session
	if r.other != 0 {
		of := v.branches[r.other]
		if of == nil {
			return ErrNoBranch
		}
		if !r.all { // with all, the session is in the branch already, answers included
			s := v.at(of, r.version)
			if s == nil {
				return ErrNoVersion
			}
			if as, _ = s.Sessions.Get(r.session2); as == nil {
				return ErrNoVersion
			}
		}
		v.starts[started{Place{r.other, r.session2}, r.machine}] = Place{b.ID, r.session}
	}
	v.publish(b, fs.Attach(b.Head(), r.session, r.machine, as))
	return nil
}

// Hello is what a client says of itself when it connects. All of it but the machine is what the guest remembers, which
// is the memory of another machine when it was started from a point.
type Hello struct {
	Session fs.SessionID
	Branch  uint64 // 0 for a new mount
	Seen    uint64
	Epoch   uint64
	// Machine is who the worker says it is.
	Machine string
	// Want is the branch it is to have if it was started from a point, by its label: a name, or empty for one of its own.
	Want string
}

// Welcome is where the client belongs.
type Welcome struct {
	Place
	Seen, Epoch uint64
	Forked      bool
}

// Attach finds out what has become of a machine since it was last heard of, and gives it its place.
func (v *Volume) Attach(h Hello) (Welcome, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.moving()
	now := v.now()
	welcome := func(p Place, forked bool) (Welcome, error) {
		return Welcome{p, v.branches[p.Branch].Head().Version, uint64(len(v.epochs)), forked}, nil
	}
	if h.Branch == 0 {
		b := v.branches[Main]
		if h.Want != "" {
			if b = v.named(h.Want); b == nil {
				return Welcome{}, fmt.Errorf("%w: %s", ErrNoBranch, h.Want)
			}
		}
		if s, ok := b.Head().Sessions.Get(h.Session); !ok {
			if err := v.take(&record{kind: recAttach, branch: b.ID, session: h.Session, machine: h.Machine, now: now}); err != nil {
				return Welcome{}, err
			}
		} else if s.Machine != h.Machine {
			// It was captured between its first hello and the answer. It has seen nothing yet, and so it is a new mount.
			h.Session = derived(h, 0)
			if _, ok := b.Head().Sessions.Get(h.Session); !ok {
				if err := v.take(&record{kind: recAttach, branch: b.ID, session: h.Session, machine: h.Machine, now: now}); err != nil {
					return Welcome{}, err
				}
			}
		}
		return welcome(Place{b.ID, h.Session}, false)
	}
	from := Place{h.Branch, h.Session}
	of := v.branches[from.Branch]
	if of == nil {
		return Welcome{}, ErrNoBranch
	}
	if int(h.Epoch) < len(v.epochs) && h.Seen > v.epochs[h.Epoch][of.ID] || h.Seen > of.Head().Version || int(h.Epoch) > len(v.epochs) {
		return Welcome{}, ErrLost
	}
	s, _ := of.Head().Sessions.Get(h.Session)
	if s != nil && s.Machine == h.Machine {
		return welcome(from, false)
	}
	// Another machine than the one that has the session, so it was started from that one's point. It may have been here
	// before and not have received the answer.
	if to, ok := v.starts[started{from, h.Machine}]; ok {
		return welcome(to, true)
	}
	if h.Want == "" {
		id := v.lastID + 1
		err := v.take(&record{kind: recBranch, branch: id, other: of.ID, version: h.Seen, session: h.Session, machine: h.Machine, now: now})
		if err == nil {
			err = v.narrow(from, h.Seen)
		}
		if err != nil {
			return Welcome{}, err
		}
		return welcome(Place{id, h.Session}, true)
	}
	b := v.named(h.Want)
	if b == nil {
		return Welcome{}, fmt.Errorf("%w: %s", ErrNoBranch, h.Want)
	}
	r := &record{kind: recAttach, branch: b.ID, session: h.Session, machine: h.Machine, now: now}
	if s, ok := b.Head().Sessions.Get(h.Session); ok && s.Machine == "" && b.Of == of.ID {
		// Its place in a group's branch is waiting for it. All it has seen must be part of what that branch began as.
		if h.Seen > b.Base.Version {
			return Welcome{}, fmt.Errorf("%w: the machine was captured after branch %s was made", ErrNoVersion, h.Want)
		}
		r.session2, r.other, r.version, r.all = h.Session, of.ID, h.Seen, true
		err := v.take(r)
		if err == nil {
			err = v.narrow(from, h.Seen)
		}
		if err != nil {
			return Welcome{}, err
		}
		return welcome(Place{b.ID, h.Session}, true)
	}
	// It joins a folder that goes on without it. It has only moved forward if that is the branch it knows, or one that
	// was made from it later.
	if ok, reach := v.after(b, of.ID); !ok || h.Seen > reach {
		return Welcome{}, fmt.Errorf("%w: branch %s does not have what the machine has seen", ErrNoVersion, h.Want)
	}
	r.session, r.session2, r.other, r.version = derived(h, of.ID), h.Session, of.ID, h.Seen
	err := v.take(r)
	if err == nil {
		err = v.narrow(from, h.Seen)
	}
	if err != nil {
		return Welcome{}, err
	}
	return welcome(Place{b.ID, r.session}, true)
}

// derived is the session of a machine that remembers the session of another.
func derived(h Hello, of uint64) fs.SessionID {
	sum := sha256.Sum256(fmt.Appendf(nil, "%x %q %d %d", h.Session, h.Machine, of, h.Seen))
	return string(sum[:16])
}

// after says whether a branch is another one or was made from it, and the last version of that one that it has.
func (v *Volume) after(b *Branch, of uint64) (bool, uint64) {
	reach := b.Head().Version
	for b != nil {
		if b.ID == of {
			return true, reach
		}
		if b.Base != nil {
			reach = b.Base.Version
		}
		b = v.branches[b.Of]
	}
	return false, 0
}

// Detach ends a session, for a mount that is no more.
func (v *Volume) Detach(p Place) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.moving()
	b := v.branches[p.Branch]
	if b == nil {
		return ErrNoBranch
	}
	if _, ok := b.Head().Sessions.Get(p.Session); !ok {
		return nil
	}
	return v.take(&record{kind: recDetach, branch: p.Branch, session: p.Session})
}

// Hold begins to keep every version from `seen` on, for a machine that is about to be captured. If it was about to be
// before, it has been by now: a worker captures a machine once at a time.
func (v *Volume) Hold(p Place, seen uint64) (*Hold, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	b := v.branches[p.Branch]
	if b == nil {
		return nil, ErrNoBranch
	}
	s, ok := b.Head().Sessions.Get(p.Session)
	if !ok {
		return nil, ErrNoBranch
	}
	id := v.lastID + 1
	err := v.take(&record{kind: recHold, branch: b.ID, other: id, version: seen, session: p.Session, machine: s.Machine, now: v.now()})
	if err != nil {
		return nil, err
	}
	for _, x := range v.holds {
		if x.Open && x.Branch == p.Branch && x.Session == p.Session && x.ID != id {
			if err := v.keep(x); err != nil {
				return nil, err
			}
		}
	}
	h := v.holds[id]
	h.seen = map[uint64]uint64{}
	for version := range h.states {
		h.seen[version] = seen // its answer may be on the way
	}
	return h, nil
}

// Holding is the hold of a session that still takes versions in, or nil.
func (v *Volume) Holding(p Place) *Hold {
	v.mu.Lock()
	defer v.mu.Unlock()
	var last *Hold
	for _, h := range v.holds {
		if h.Open && h.Branch == p.Branch && h.Session == p.Session && (last == nil || h.ID > last.ID) {
			last = h
		}
	}
	return last
}

// Saw notes that the session of a hold is about to be told of a version, and what it had said by now that it knew.
func (v *Volume) Saw(h *Hold, version, knew uint64) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !h.Open || h.seen == nil {
		return
	}
	if before, ok := h.seen[version]; !ok || knew < before {
		h.seen[version] = knew
	}
}

// Keep ends a hold's time: of the versions it has, those its session saw stay.
func (v *Volume) Keep(h *Hold) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.keep(h)
}

func (v *Volume) keep(h *Hold) error {
	if v.holds[h.ID] != h || !h.Open {
		return nil
	}
	r := &record{kind: recKeep, other: h.ID}
	for _, version := range h.Versions() {
		if _, ok := h.seen[version]; ok || h.seen == nil {
			r.list = append(r.list, version)
		}
	}
	return v.take(r)
}

// narrow is called with mu held when a machine has shown up that was started from a point of a session and remembers
// version seen. Until then a hold has all that its session saw in the time in which it was captured. Now the moment is
// known almost exactly, and what no other machine from the same point can ask for is given up.
//
// Those differ in what they have seen, but not by much: the point's memory may have answers in it that had arrived and
// that nobody had looked at, and each machine gets to look at some of them. When it was captured, at a moment T,
//
//   - the session knew no less than what it had said by T, and
//   - no answer had arrived that was not sent by T.
//
// This machine knows `seen`, so that was sent by T, and nothing higher was said by T. So the others know no less than what
// had been said when `seen` was sent, and no more than the last that was sent before something higher was said.
func (v *Volume) narrow(p Place, seen uint64) error {
	var h *Hold
	several := false
	for _, x := range v.holds {
		if x.Branch == p.Branch && x.Session == p.Session && x.states[seen] != nil {
			several = several || h != nil
			if h == nil || x.ID > h.ID {
				h = x
			}
		}
	}
	// A session is captured once at a time. What it saw after the last hold began is from that capture; with what it saw
	// before, it can be from that one or from an earlier one.
	if h == nil || several && seen <= h.head {
		return nil
	}
	if _, ok := h.seen[seen]; !ok {
		return nil
	}
	low, high := seen, seen
	for version, knew := range h.seen {
		if version >= seen {
			low = min(low, knew)
		}
		if knew <= seen {
			high = max(high, version)
		}
	}
	r := &record{kind: recKeep, other: h.ID}
	for _, version := range h.Versions() {
		if _, ok := h.seen[version]; ok && low <= version && version <= high {
			r.list = append(r.list, version)
		}
	}
	if !h.Open && len(r.list) == len(h.states) {
		return nil
	}
	return v.take(r)
}

// Holds are all there are, oldest first.
func (v *Volume) Holds() []*Hold {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []*Hold
	for _, h := range v.holds {
		out = append(out, h)
	}
	slices.SortFunc(out, func(a, b *Hold) int { return int(a.ID) - int(b.ID) })
	return out
}

// Forget gives up the versions of a hold.
func (v *Volume) Forget(id uint64) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.holds[id] == nil {
		return ErrNoVersion
	}
	return v.take(&record{kind: recForget, other: id})
}

// Remove drops a branch with all that only it has.
func (v *Volume) Remove(id uint64) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	switch {
	case v.branches[id] == nil:
		return ErrNoBranch
	case id == Main:
		return ErrInUse
	}
	return v.take(&record{kind: recRemove, branch: id})
}

// Freeze makes a branch for a group of machines and holds the volume still, so that no machine captured before Thaw
// has seen anything that the branch does not have.
func (v *Volume) Freeze(of *Branch, name string) (*Branch, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.frozen {
		return nil, ErrFrozen
	}
	id := v.lastID + 1
	r := &record{kind: recBranch, branch: id, other: of.ID, version: of.Head().Version, name: name, all: true, now: v.now()}
	if err := v.take(r); err != nil {
		return nil, err
	}
	v.frozen = true
	return v.branches[id], nil
}

// Thaw lets the volume change again.
func (v *Volume) Thaw() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.frozen = false
	v.still.Broadcast()
}
