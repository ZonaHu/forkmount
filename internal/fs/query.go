package fs

import (
	"syscall"
)

// Query answers an operation that changes nothing. Read answers only the attributes: the data is the caller's to get.
func Query(s *State, id SessionID, o *Op) *Reply {
	if o.Kind == Statfs {
		return &Reply{N: s.Bytes, Was: uint64(s.Inodes.Len())}
	}
	n, _ := s.Inodes.Get(o.Ino)
	if n == nil {
		return fail(syscall.ENOENT)
	}
	switch o.Kind {
	case Getattr:
	case Read:
		if n.Mode&TypeMask != File {
			return fail(syscall.EINVAL)
		}
	case Lookup:
		switch {
		case n.Mode&TypeMask != Dir:
			return fail(syscall.ENOTDIR)
		case len(o.Name) > maxName:
			return fail(syscall.ENAMETOOLONG)
		case o.Name == "..":
			n, _ = s.Inodes.Get(n.Parent)
		case o.Name != ".":
			e, ok := n.Entries.Get(o.Name)
			if !ok {
				return fail(syscall.ENOENT)
			}
			n, _ = s.Inodes.Get(e.Ino)
		}
	case Readlink:
		if n.Mode&TypeMask != Link_ {
			return fail(syscall.EINVAL)
		}
		return &Reply{Data: []byte(n.Target)}
	case Readdir:
		if n.Mode&TypeMask != Dir {
			return fail(syscall.ENOTDIR)
		}
		p := &Reply{Entries: []Entry{}, N: n.Parent}
		n.Entries.From(o.Name, func(name string, e Dirent) bool {
			if name != o.Name {
				p.Entries = append(p.Entries, Entry{name, e.Ino, e.Type})
			}
			return uint64(len(p.Entries)) < o.Len
		})
		return p
	case Getxattr:
		v, ok := n.Xattrs.Get(o.Name)
		if !ok {
			return fail(noAttribute)
		}
		return &Reply{Data: []byte(v)}
	case Listxattr:
		p := &Reply{}
		n.Xattrs.All(func(k, _ string) bool { p.Data = append(append(p.Data, k...), 0); return true })
		return p
	case Getlk:
		l := Lock{Session: id, Owner: o.Owner, Start: o.Off, End: o.Len, Type: o.Type, PID: o.PID}
		return &Reply{Lock: n.InTheWay(&l)}
	case Seek:
		return seek(n, o)
	default:
		return fail(syscall.ENOSYS)
	}
	a := n.Attr
	return &Reply{Attr: &a}
}

// seek finds data or a hole from a place on.
func seek(n *Inode, o *Op) *Reply {
	const data, hole = 3, 4
	if o.Off >= n.Size || o.Flags != data && o.Flags != hole {
		return fail(noAddress)
	}
	at := o.Off
	found := uint64(0)
	ok := false
	n.Pieces(at, n.Size-at, func(start uint64, e Extent) error {
		if o.Flags == data {
			found, ok = start, true
			return syscall.ECANCELED
		}
		if start > at {
			return syscall.ECANCELED // a hole before it
		}
		at = start + up(uint64(e.Len))
		return nil
	})
	switch {
	case o.Flags == hole:
		return &Reply{N: min(at, n.Size)}
	case ok:
		return &Reply{N: found}
	}
	return fail(noAddress)
}
