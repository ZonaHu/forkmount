package fs

import (
	"encoding/binary"

	"forkmount/internal/pmap"
)

// Root is the inode of a folder's top directory.
const Root = 1

// Block is what every extent's place in its file is a multiple of.
const Block = 4096

// The bits of Attr.Mode.
const (
	TypeMask uint32 = 0o170000
	Dir      uint32 = 0o040000
	File     uint32 = 0o100000
	Link_    uint32 = 0o120000
	setgid   uint32 = 0o002000
	setuid   uint32 = 0o004000
)

// Space is a piece of the data file. It is given back once no version of any folder has an extent in it.
type Space struct {
	Off uint64
	Len uint32 // how much was set aside
}

// Extent is where Len bytes of a file are: From bytes into a Space. What a file has no extent for is zeros.
type Extent struct {
	In   *Space
	From uint32
	Len  uint32
}

// At is the extent's place in the data file.
func (e Extent) At() uint64 { return e.In.Off + uint64(e.From) }

// Dirent is what a directory has under a name.
type Dirent struct {
	Ino  uint64
	Type uint32
}

// Inode is one version of a file, a directory or whatever else has attributes. It never changes.
type Inode struct {
	Attr
	Parent  uint64 // of a directory
	Entries pmap.Map[string, Dirent]
	Extents pmap.Map[uint64, Extent]
	Target  string // of a symbolic link
	Xattrs  pmap.Map[string, string]
	Locks   []Lock
	Opens   uint32 // how many sessions have it open
}

// Session is a machine's mount as one version of the folder knows it.
type Session struct {
	Machine string
	// The answers to its changes that it has not said it received, by request.
	Replies pmap.Map[uint64, *Reply]
	// Every request up to this one was answered, and the answer arrived. It is not asked again.
	Done   uint64
	Opens  pmap.Map[uint64, uint32]
	Locked pmap.Map[uint64, uint32]
}

// SessionID names a mount. The client makes it at random. It is kept as a string for use as a key.
type SessionID = string

// State is one version of a folder. It never changes.
type State struct {
	Version  uint64
	Bytes    uint64 // the sum of all files' Blocks, in bytes
	Inodes   pmap.Map[uint64, *Inode]
	Sessions pmap.Map[SessionID, *Session]
}

// New is an empty folder.
func New(now int64) *State {
	s := &State{}
	s.Inodes = s.Inodes.Set(Root, &Inode{Parent: Root,
		Attr: Attr{Ino: Root, Mode: Dir | 0o755, Nlink: 2, Atime: now, Mtime: now, Ctime: now}})
	return s
}

// Lock is a lock on a range of a file: by fcntl, or by flock, which is always of all of it. End is the last byte.
type Lock struct {
	Session    SessionID
	Owner      uint64
	Start, End uint64
	Type, PID  uint32
	Flock      bool
}

func (l *Lock) append(b []byte) []byte {
	b = AppendString(b, l.Session)
	flock := uint64(0)
	if l.Flock {
		flock = 1
	}
	for _, v := range [...]uint64{l.Owner, l.Start, l.End, uint64(l.Type), uint64(l.PID), flock} {
		b = binary.AppendUvarint(b, v)
	}
	return b
}

func readLock(r *Reader) Lock {
	l := Lock{Session: r.String()}
	l.Owner, l.Start, l.End = r.Uvarint(), r.Uvarint(), r.Uvarint()
	l.Type, l.PID, l.Flock = uint32(r.Uvarint()), uint32(r.Uvarint()), r.Uvarint() == 1
	return l
}

func (l *Lock) sameOwner(o *Lock) bool {
	return l.Session == o.Session && l.Owner == o.Owner && l.Flock == o.Flock
}

func (l *Lock) conflicts(o *Lock) bool {
	return l.Flock == o.Flock && !l.sameOwner(o) && (l.Type == WriteLock || o.Type == WriteLock) &&
		l.Start <= o.End && o.Start <= l.End
}

// InTheWay is a lock that keeps l from being taken, or nil.
func (n *Inode) InTheWay(l *Lock) *Lock {
	for i := range n.Locks {
		if n.Locks[i].conflicts(l) {
			return &n.Locks[i]
		}
	}
	return nil
}

// locked is the locks after l was taken, or given back when its type is NoLock.
func locked(have []Lock, l Lock) []Lock {
	var out []Lock
	for _, h := range have {
		if !h.sameOwner(&l) || h.End < l.Start || h.Start > l.End {
			out = append(out, h)
			continue
		}
		if h.Start < l.Start {
			before := h
			before.End = l.Start - 1
			out = append(out, before)
		}
		if h.End > l.End {
			after := h
			after.Start = l.End + 1
			out = append(out, after)
		}
	}
	if l.Type != NoLock {
		// Beside a lock of the same owner and type it becomes one with it, so that a program that locks byte after byte
		// does not grow the list.
		for i := 0; i < len(out); {
			h := out[i]
			beside := h.sameOwner(&l) && h.Type == l.Type &&
				(h.End+1 == l.Start && h.End+1 != 0 || l.End+1 == h.Start && l.End+1 != 0)
			if !beside {
				i++
				continue
			}
			l.Start, l.End = min(l.Start, h.Start), max(l.End, h.End)
			out = append(out[:i], out[i+1:]...)
		}
		out = append(out, l)
	}
	return out
}
