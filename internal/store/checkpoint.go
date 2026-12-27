package store

import (
	"bufio"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"slices"
	"time"

	"forkmount/internal/fs"
	"forkmount/internal/pmap"
)

// A checkpoint is every version that is kept, with all they share written once. Each node of a map is written after
// those below it, and named afterwards by its number. Number 0 is no node.

const magic = "forkmount checkpoint 1\n"

// whole is what a checkpoint is made of: what in a volume changes in place is copied, the rest never changes.
type whole struct {
	branches []*Branch
	heads    []*fs.State
	holds    []Hold
	starts   map[started]Place
	epochs   []epoch
	boot     string
	lastID   uint64
	lastData uint64
	lastNow  int64
}

func (v *Volume) snapshot() whole {
	w := whole{starts: map[started]Place{}, epochs: slices.Clone(v.epochs), boot: v.boot, lastID: v.lastID, lastData: v.lastData, lastNow: v.lastNow}
	for _, b := range v.branches {
		w.branches = append(w.branches, &Branch{ID: b.ID, Name: b.Name, Of: b.Of, Base: b.Base, Merged: b.Merged, Made: b.Made, Machine: b.Machine})
		w.heads = append(w.heads, b.Head())
	}
	for _, h := range v.holds {
		c := *h
		c.states = map[uint64]*fs.State{}
		for k, s := range h.states {
			c.states[k] = s
		}
		w.holds = append(w.holds, c)
	}
	for k, p := range v.starts {
		w.starts[k] = p
	}
	return w
}

type writer struct {
	w    *bufio.Writer
	last map[any]uint64
	n    uint64
	buf  []byte
}

func (w *writer) num(vs ...uint64) {
	for _, v := range vs {
		w.buf = binary.AppendUvarint(w.buf[:0], v)
		w.w.Write(w.buf)
	}
}

func (w *writer) str(s string) {
	w.num(uint64(len(s)))
	w.w.WriteString(s)
}

// The kinds of thing in a checkpoint.
const (
	isEnd = iota
	isSpace
	isExtent
	isEntry
	isXattr
	isInode
	isReply
	isOpen
	isSession
	isState
)

func (w *writer) named(p any) uint64 {
	w.n++
	w.last[p] = w.n
	return w.n
}

// nodes writes a map and answers the number of its top.
func nodes[K pmap.Key, V comparable](w *writer, kind uint64, n *pmap.Node[K, V], below func(V), value func(V)) uint64 {
	if n == nil {
		return 0
	}
	if at, ok := w.last[n]; ok {
		return at
	}
	l, r := nodes(w, kind, n.L, below, value), nodes(w, kind, n.R, below, value)
	below(n.V)
	w.num(kind, l, r)
	switch k := any(n.K).(type) {
	case uint64:
		w.num(k)
	case string:
		w.str(k)
	}
	value(n.V)
	return w.named(n)
}

func (w *writer) extents(m pmap.Map[uint64, fs.Extent]) uint64 {
	return nodes(w, isExtent, m.Root, func(e fs.Extent) {
		if w.last[e.In] == 0 {
			w.num(isSpace, e.In.Off, uint64(e.In.Len))
			w.named(e.In)
		}
	}, func(e fs.Extent) { w.num(w.last[e.In], uint64(e.From), uint64(e.Len)) })
}

func (w *writer) opens(m pmap.Map[uint64, uint32]) uint64 {
	return nodes(w, isOpen, m.Root, func(uint32) {}, func(v uint32) { w.num(uint64(v)) })
}

func (w *writer) state(s *fs.State) uint64 {
	if at, ok := w.last[s]; ok {
		return at
	}
	inodes := nodes(w, isInode, s.Inodes.Root, func(n *fs.Inode) {
		w.extents(n.Extents)
		nodes(w, isEntry, n.Entries.Root, func(fs.Dirent) {}, func(e fs.Dirent) { w.num(e.Ino, uint64(e.Type)) })
		nodes(w, isXattr, n.Xattrs.Root, func(string) {}, w.str)
	}, func(n *fs.Inode) {
		w.w.Write(n.Attr.Append(nil))
		w.num(n.Parent, w.number(n.Extents.Root == nil, n.Extents.Root), w.number(n.Entries.Root == nil, n.Entries.Root),
			w.number(n.Xattrs.Root == nil, n.Xattrs.Root), uint64(n.Opens), uint64(len(n.Locks)))
		for _, l := range n.Locks {
			p := fs.Reply{Lock: &l}
			w.str(string(p.Append(nil)))
		}
		w.str(n.Target)
	})
	sessions := nodes(w, isSession, s.Sessions.Root, func(n *fs.Session) {
		nodes(w, isReply, n.Replies.Root, func(*fs.Reply) {}, func(p *fs.Reply) { w.str(string(p.Append(nil))) })
		w.opens(n.Opens)
		w.opens(n.Locked)
	}, func(n *fs.Session) {
		w.str(n.Machine)
		w.num(n.Done, w.number(n.Replies.Root == nil, n.Replies.Root), w.number(n.Opens.Root == nil, n.Opens.Root),
			w.number(n.Locked.Root == nil, n.Locked.Root))
	})
	w.num(isState, s.Version, s.Bytes, inodes, sessions)
	return w.named(s)
}

func (w *writer) number(none bool, n any) uint64 {
	if none {
		return 0
	}
	return w.last[n]
}

func (v *Volume) writeCheckpoint(at uint64, all whole) error {
	name := v.file(numberedName("checkpoint", at))
	f, err := os.OpenFile(name+".new", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	check := crc32.New(castagnoli)
	w := &writer{w: bufio.NewWriterSize(io.MultiWriter(f, check), 1<<20), last: map[any]uint64{}}
	w.w.WriteString(magic)
	w.num(pmap.Seed)
	for _, s := range all.heads {
		w.state(s)
	}
	for _, b := range all.branches {
		w.state(b.Base)
		w.state(b.Merged)
	}
	for _, h := range all.holds {
		for _, version := range h.Versions() {
			w.state(h.states[version])
		}
	}
	w.num(isEnd, all.lastID, all.lastData, uint64(all.lastNow), uint64(len(all.epochs)))
	w.str(all.boot)
	for _, e := range all.epochs {
		w.num(uint64(len(e)))
		for k, version := range e {
			w.num(k, version)
		}
	}
	w.num(uint64(len(all.branches)))
	for i, b := range all.branches {
		w.num(b.ID, b.Of, uint64(b.Made.UnixNano()), w.last[b.Base], w.last[b.Merged], w.last[all.heads[i]])
		w.str(b.Name)
		w.str(b.Machine)
	}
	w.num(uint64(len(all.holds)))
	for _, h := range all.holds {
		open := uint64(0)
		if h.Open {
			open = 1
		}
		w.num(h.ID, h.Branch, uint64(h.At.UnixNano()), open, uint64(len(h.states)))
		w.str(h.Session)
		w.str(h.Machine)
		for _, version := range h.Versions() {
			w.num(w.last[h.states[version]])
		}
	}
	w.num(uint64(len(all.starts)))
	for k, p := range all.starts {
		w.num(k.Branch, p.Branch)
		w.str(k.Session)
		w.str(k.machine)
		w.str(p.Session)
	}
	if err := w.w.Flush(); err != nil {
		return err
	}
	if _, err := f.Write(binary.LittleEndian.AppendUint32(nil, check.Sum32())); err != nil {
		return err
	}
	if err := f.Sync(); err != nil {
		return err
	}
	return os.Rename(name+".new", name)
}

var errDamaged = errors.New("it is damaged")

func (v *Volume) readCheckpoint(at uint64) (err error) {
	b, err := os.ReadFile(v.file(numberedName("checkpoint", at)))
	if err != nil {
		return err
	}
	if len(b) < len(magic)+4 || string(b[:len(magic)]) != magic {
		return errDamaged
	}
	body := b[:len(b)-4]
	if sum(body) != binary.LittleEndian.Uint32(b[len(b)-4:]) {
		return errDamaged
	}
	// With its checksum right it can only be wrong if this program wrote it wrong.
	defer func() {
		if recover() != nil {
			err = errDamaged
		}
	}()
	r := &fs.Reader{B: body[len(magic):]}
	if r.Uvarint() != pmap.Seed {
		return errors.New("it was made with another seed")
	}
	things := []any{nil}
	for !r.Bad {
		var thing any
		switch r.Uvarint() {
		case isEnd:
			v.readRest(r, things)
			if r.Bad || len(r.B) > 0 {
				return errDamaged
			}
			return nil
		case isSpace:
			thing = &fs.Space{Off: r.Uvarint(), Len: uint32(r.Uvarint())}
		case isExtent:
			thing = node(r, things, r.Uvarint, func() fs.Extent {
				return fs.Extent{In: things[r.Uvarint()].(*fs.Space), From: uint32(r.Uvarint()), Len: uint32(r.Uvarint())}
			})
		case isEntry:
			thing = node(r, things, r.String, func() fs.Dirent { return fs.Dirent{Ino: r.Uvarint(), Type: uint32(r.Uvarint())} })
		case isXattr:
			thing = node(r, things, r.String, r.String)
		case isInode:
			thing = node(r, things, r.Uvarint, func() *fs.Inode {
				n := &fs.Inode{Attr: fs.ReadAttr(r), Parent: r.Uvarint()}
				n.Extents.Root = get[*pmap.Node[uint64, fs.Extent]](r, things)
				n.Entries.Root = get[*pmap.Node[string, fs.Dirent]](r, things)
				n.Xattrs.Root = get[*pmap.Node[string, string]](r, things)
				n.Opens = uint32(r.Uvarint())
				for i := r.Uvarint(); i > 0 && !r.Bad; i-- {
					p, err := fs.ReadReply([]byte(r.String()))
					if err != nil {
						panic(err)
					}
					n.Locks = append(n.Locks, *p.Lock)
				}
				n.Target = r.String()
				return n
			})
		case isReply:
			thing = node(r, things, r.Uvarint, func() *fs.Reply {
				p, err := fs.ReadReply([]byte(r.String()))
				if err != nil {
					panic(err)
				}
				return p
			})
		case isOpen:
			thing = node(r, things, r.Uvarint, func() uint32 { return uint32(r.Uvarint()) })
		case isSession:
			thing = node(r, things, r.String, func() *fs.Session {
				s := &fs.Session{Machine: r.String(), Done: r.Uvarint()}
				s.Replies.Root = get[*pmap.Node[uint64, *fs.Reply]](r, things)
				s.Opens.Root = get[*pmap.Node[uint64, uint32]](r, things)
				s.Locked.Root = get[*pmap.Node[uint64, uint32]](r, things)
				return s
			})
		case isState:
			s := &fs.State{Version: r.Uvarint(), Bytes: r.Uvarint()}
			s.Inodes.Root = get[*pmap.Node[uint64, *fs.Inode]](r, things)
			s.Sessions.Root = get[*pmap.Node[string, *fs.Session]](r, things)
			thing = s
		default:
			return errDamaged
		}
		things = append(things, thing)
	}
	return errDamaged
}

func get[T any](r *fs.Reader, things []any) T {
	var none T
	if i := r.Uvarint(); i != 0 {
		return things[i].(T)
	}
	return none
}

func node[K pmap.Key, V comparable](r *fs.Reader, things []any, key func() K, value func() V) *pmap.Node[K, V] {
	left, right := get[*pmap.Node[K, V]](r, things), get[*pmap.Node[K, V]](r, things)
	k := key()
	return pmap.Make(k, value(), left, right)
}

func (v *Volume) readRest(r *fs.Reader, things []any) {
	v.lastID, v.lastData, v.lastNow = r.Uvarint(), r.Uvarint(), int64(r.Uvarint())
	epochs := r.Uvarint()
	v.boot = r.String()
	for ; epochs > 0 && !r.Bad; epochs-- {
		e := epoch{}
		for i := r.Uvarint(); i > 0 && !r.Bad; i-- {
			k := r.Uvarint()
			e[k] = r.Uvarint()
		}
		v.epochs = append(v.epochs, e)
	}
	for i := r.Uvarint(); i > 0 && !r.Bad; i-- {
		b := &Branch{ID: r.Uvarint(), Of: r.Uvarint(), Made: time.Unix(0, int64(r.Uvarint())), wake: make(chan struct{})}
		b.Base = get[*fs.State](r, things)
		b.Merged = get[*fs.State](r, things)
		b.head.Store(get[*fs.State](r, things))
		b.Name, b.Machine = r.String(), r.String()
		v.branches[b.ID] = b
	}
	for i := r.Uvarint(); i > 0 && !r.Bad; i-- {
		h := &Hold{ID: r.Uvarint(), Branch: r.Uvarint(), At: time.Unix(0, int64(r.Uvarint())), Open: r.Uvarint() == 1,
			states: map[uint64]*fs.State{}, seen: map[uint64]bool{}}
		n := r.Uvarint()
		h.Session, h.Machine = r.String(), r.String()
		for ; n > 0 && !r.Bad; n-- {
			s := get[*fs.State](r, things)
			h.states[s.Version] = s
		}
		v.holds[h.ID] = h
	}
	for i := r.Uvarint(); i > 0 && !r.Bad; i-- {
		of, to := r.Uvarint(), r.Uvarint()
		k := started{Place{of, r.String()}, r.String()}
		v.starts[k] = Place{to, r.String()}
	}
}
