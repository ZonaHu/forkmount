package fs

import (
	"strings"
	"syscall"

	"forkmount/internal/pmap"
)

const (
	maxName   = 255
	maxTarget = 4095
	maxXattr  = 64 << 10
	maxLinks  = 1 << 20
	maxLocks  = 4096
	// MaxSize is the largest file there can be.
	MaxSize = 1 << 50
)

// Change is one operation as the log has it: who asked, when, and where the data was put that it brought.
type Change struct {
	Session SessionID
	Request uint64
	// Every request of the session up to this one was answered, and the answer arrived.
	Done uint64
	Now  int64
	Op   *Op
	Put  []Extent // of a Write: its data, each but the last ending at a multiple of Block in the file; and see Edges
}

// change is a State in the making.
type change struct {
	State
	*Change
	session *Session
	dataVer uint64
}

// Apply does one change. The state it answers is s itself when nothing was changed. Whether the session has asked for
// it before is for the caller to find out, with Answered.
//
// dataVer has to be a number above Root that no other change of any branch gives. An inode that this makes has it for its
// number, so that a number means the same inode in all branches.
func Apply(s *State, c *Change, dataVer uint64) (*State, *Reply) {
	session, ok := s.Sessions.Get(c.Session)
	if !ok || c.Request <= session.Done {
		return s, fail(syscall.ESTALE)
	}
	w := &change{*s, c, session, dataVer}
	p := w.do(c.Op)
	if p.Errno != 0 {
		return s, p
	}
	w.Version++
	after := *w.session
	after.Done = max(after.Done, min(c.Done, c.Request-1))
	after.Replies = trimmed(after.Replies, after.Done).Set(c.Request, p)
	w.Sessions = w.Sessions.Set(c.Session, &after)
	return &w.State, p
}

func trimmed(m pmap.Map[uint64, *Reply], done uint64) pmap.Map[uint64, *Reply] {
	for m.Root != nil {
		first := m.Root
		for first.L != nil {
			first = first.L
		}
		if first.K > done {
			break
		}
		m = m.Delete(first.K)
	}
	return m
}

// Answered is what the session was answered to a change it asked for before, or nil.
func Answered(s *State, id SessionID, request uint64) *Reply {
	if session, ok := s.Sessions.Get(id); ok {
		if p, ok := session.Replies.Get(request); ok {
			return p
		}
	}
	return nil
}

func fail(e syscall.Errno) *Reply { return &Reply{Errno: number(e)} }

func (w *change) inode(ino uint64) *Inode {
	n, _ := w.Inodes.Get(ino)
	return n
}

// edit is a copy of an inode that may be changed until it is put back.
func edit(n *Inode) *Inode { c := *n; return &c }

func (w *change) put(n *Inode) *Inode {
	w.Inodes = w.Inodes.Set(n.Ino, n)
	return n
}

func (w *change) dir(ino uint64) (*Inode, syscall.Errno) {
	n := w.inode(ino)
	switch {
	case n == nil || n.Nlink == 0:
		return nil, syscall.ENOENT
	case n.Mode&TypeMask != Dir:
		return nil, syscall.ENOTDIR
	}
	return n, 0
}

func validName(name string) syscall.Errno {
	switch {
	case len(name) > maxName:
		return syscall.ENAMETOOLONG
	case name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00"):
		return syscall.EINVAL
	}
	return 0
}

func (w *change) do(o *Op) *Reply {
	switch o.Kind {
	case Create, Mknod, Mkdir, Symlink:
		return w.make(o)
	case Link:
		return w.link(o)
	case Unlink, Rmdir:
		return w.remove(o)
	case Rename:
		return w.rename(o)
	case Setattr:
		return w.setattr(o)
	case Write:
		return w.write(o)
	case Fallocate:
		return w.fallocate(o)
	case CopyRange:
		return w.copyRange(o)
	case Setxattr, Removexattr:
		return w.xattr(o)
	case Open:
		return w.open(o)
	case Close:
		return w.close(o)
	case Setlk:
		return w.lock(o)
	case Unlock:
		return w.unlock(o)
	}
	return fail(syscall.ENOSYS)
}

// enter gives an inode a name in a directory. The directory's link count is the caller's to change.
func (w *change) enter(dir *Inode, name string, n *Inode) *Inode {
	d := edit(dir)
	d.Entries = d.Entries.Set(name, Dirent{n.Ino, n.Mode & TypeMask})
	d.Mtime, d.Ctime = w.Now, w.Now
	return d
}

func (w *change) make(o *Op) *Reply {
	dir, e := w.dir(o.Ino)
	if e == 0 {
		e = validName(o.Name)
	}
	if e != 0 {
		return fail(e)
	}
	if have, ok := dir.Entries.Get(o.Name); ok {
		// Another machine made the file between this one's lookup and its create. Without O_EXCL that is an open.
		n := w.inode(have.Ino)
		if o.Kind != Create || o.Flags&NoReplace != 0 || have.Type != File {
			return fail(syscall.EEXIST)
		}
		return w.open(&Op{Kind: Open, Ino: n.Ino, Flags: o.Valid & Truncate, Valid: o.Valid & KillPriv})
	}
	n := &Inode{Attr: Attr{Ino: w.dataVer, Mode: o.Mode, Nlink: 1, UID: o.UID, GID: o.GID, Rdev: o.Rdev,
		Atime: w.Now, Mtime: w.Now, Ctime: w.Now, DataVer: w.dataVer}}
	switch o.Kind {
	case Create:
		n.Mode = n.Mode&^TypeMask | File
	case Mknod:
		switch n.Mode & TypeMask {
		case 0:
			n.Mode |= File
		case Dir, Link_:
			return fail(syscall.EPERM)
		}
	case Mkdir:
		n.Mode, n.Nlink, n.Parent = n.Mode&^TypeMask|Dir, 2, dir.Ino
	case Symlink:
		if o.Name2 == "" {
			return fail(syscall.ENOENT)
		} else if len(o.Name2) > maxTarget {
			return fail(syscall.ENAMETOOLONG)
		}
		n.Mode, n.Target, n.Size = Link_|0o777, o.Name2, uint64(len(o.Name2))
	}
	if dir.Mode&setgid != 0 {
		n.GID = dir.GID
		if o.Kind == Mkdir {
			n.Mode |= setgid
		}
	}
	d := w.enter(dir, o.Name, n)
	if o.Kind == Mkdir {
		d.Nlink++
	}
	w.put(d)
	w.put(n)
	if o.Kind == Create {
		w.opened(n)
	}
	return w.attr(n.Ino)
}

func (w *change) attr(ino uint64) *Reply {
	a := w.inode(ino).Attr
	return &Reply{Attr: &a}
}

func (w *change) link(o *Op) *Reply {
	dir, e := w.dir(o.Ino2)
	if e == 0 {
		e = validName(o.Name)
	}
	n := w.inode(o.Ino)
	switch {
	case e != 0:
		return fail(e)
	case n == nil || n.Nlink == 0:
		return fail(syscall.ENOENT)
	case n.Mode&TypeMask == Dir:
		return fail(syscall.EPERM)
	case n.Nlink >= maxLinks:
		return fail(syscall.EMLINK)
	}
	if _, ok := dir.Entries.Get(o.Name); ok {
		return fail(syscall.EEXIST)
	}
	n = edit(n)
	n.Nlink++
	n.Ctime = w.Now
	w.put(w.enter(dir, o.Name, w.put(n)))
	return w.attr(n.Ino)
}

func (w *change) remove(o *Op) *Reply {
	dir, e := w.dir(o.Ino)
	if e != 0 {
		return fail(e)
	}
	have, ok := dir.Entries.Get(o.Name)
	if !ok {
		return fail(syscall.ENOENT)
	}
	d := edit(dir)
	d.Entries = d.Entries.Delete(o.Name)
	d.Mtime, d.Ctime = w.Now, w.Now
	if o.Kind == Rmdir {
		switch n := w.inode(have.Ino); {
		case have.Type != Dir:
			return fail(syscall.ENOTDIR)
		case n.Entries.Len() > 0:
			return fail(syscall.ENOTEMPTY)
		}
		d.Nlink--
	} else if have.Type == Dir {
		return fail(syscall.EISDIR)
	}
	w.put(d)
	w.unlinked(have.Ino)
	return &Reply{}
}

// unlinked takes one name from an inode, or all from a directory, and drops the inode when nobody needs it any more.
func (w *change) unlinked(ino uint64) {
	n := edit(w.inode(ino))
	if n.Nlink--; n.Mode&TypeMask == Dir {
		n.Nlink = 0
	}
	n.Ctime = w.Now
	w.put(n)
	w.dropUnused(n)
}

func (w *change) dropUnused(n *Inode) {
	if n.Nlink == 0 && n.Opens == 0 {
		w.Bytes -= n.Blocks * 512
		w.Inodes = w.Inodes.Delete(n.Ino)
	}
}

func (w *change) rename(o *Op) *Reply {
	from, e := w.dir(o.Ino)
	if e != 0 {
		return fail(e)
	}
	to, e := w.dir(o.Ino2)
	if e == 0 {
		e = validName(o.Name2)
	}
	if e != 0 {
		return fail(e)
	}
	moved, ok := from.Entries.Get(o.Name)
	if !ok {
		return fail(syscall.ENOENT)
	}
	there, taken := to.Entries.Get(o.Name2)
	exchange := o.Flags&Exchange != 0
	switch {
	case o.Flags&^(NoReplace|Exchange) != 0 || o.Flags == NoReplace|Exchange:
		return fail(syscall.EINVAL)
	case taken && o.Flags&NoReplace != 0:
		return fail(syscall.EEXIST)
	case !taken && exchange:
		return fail(syscall.ENOENT)
	case moved.Type == Dir && w.within(to.Ino, moved.Ino), exchange && there.Type == Dir && w.within(from.Ino, there.Ino):
		return fail(syscall.EINVAL)
	case taken && there.Ino == moved.Ino:
		return &Reply{}
	}
	if taken && !exchange {
		switch {
		case moved.Type == Dir && there.Type != Dir:
			return fail(syscall.ENOTDIR)
		case moved.Type != Dir && there.Type == Dir:
			return fail(syscall.EISDIR)
		case there.Type == Dir && w.inode(there.Ino).Entries.Len() > 0:
			return fail(syscall.ENOTEMPTY)
		}
	}
	// One step at a time, each on what the last one left: from and to can be the same directory.
	w.entry(from.Ino, o.Name, nil)
	if taken {
		w.entry(to.Ino, o.Name2, nil)
	}
	w.entry(to.Ino, o.Name2, &moved)
	w.touch(moved.Ino, to.Ino)
	switch {
	case exchange:
		w.entry(from.Ino, o.Name, &there)
		w.touch(there.Ino, from.Ino)
	case taken:
		w.unlinked(there.Ino)
	}
	return &Reply{}
}

// entry sets or takes away a name, and counts a directory's subdirectories.
func (w *change) entry(dir uint64, name string, e *Dirent) {
	d := edit(w.inode(dir))
	if e == nil {
		if have, _ := d.Entries.Get(name); have.Type == Dir {
			d.Nlink--
		}
		d.Entries = d.Entries.Delete(name)
	} else {
		if e.Type == Dir {
			d.Nlink++
		}
		d.Entries = d.Entries.Set(name, *e)
	}
	d.Mtime, d.Ctime = w.Now, w.Now
	w.put(d)
}

func (w *change) touch(ino, parent uint64) {
	n := edit(w.inode(ino))
	n.Ctime = w.Now
	if n.Mode&TypeMask == Dir {
		n.Parent = parent
	}
	w.put(n)
}

// within says whether a directory is another one or somewhere below it.
func (w *change) within(dir, above uint64) bool {
	for dir != above {
		if dir == Root {
			return false
		}
		dir = w.inode(dir).Parent
	}
	return true
}

func (w *change) setattr(o *Op) *Reply {
	n := w.inode(o.Ino)
	if n == nil {
		return fail(syscall.ENOENT)
	}
	was := n.DataVer
	n = edit(n)
	if o.Valid&SetSize != 0 {
		if e := w.resize(n, o.Len); e != 0 {
			return fail(e)
		}
		n.Mtime = w.Now
	}
	if o.Valid&SetMode != 0 {
		n.Mode = n.Mode&TypeMask | o.Mode&^TypeMask
	}
	if o.Valid&SetUID != 0 {
		n.UID = o.UID
	}
	if o.Valid&SetGID != 0 {
		n.GID = o.GID
	}
	if o.Valid&(SetUID|SetGID|KillPriv) != 0 && o.Valid&SetMode == 0 && n.Mode&TypeMask == File {
		killPriv(n)
	}
	if o.Valid&SetAtime != 0 {
		n.Atime = o.Atime
	}
	if o.Valid&SetMtime != 0 {
		n.Mtime = o.Mtime
	}
	if o.Valid&SetAtimeNow != 0 {
		n.Atime = w.Now
	}
	if o.Valid&SetMtimeNow != 0 {
		n.Mtime = w.Now
	}
	n.Ctime = w.Now
	w.put(n)
	p := w.attr(n.Ino)
	p.Was = was
	return p
}

// killPriv takes from a file what lets it run with more rights than those who run it have.
func killPriv(n *Inode) {
	n.Mode &^= setuid
	if n.Mode&0o010 != 0 {
		n.Mode &^= setgid
	}
	n.Xattrs = n.Xattrs.Delete("security.capability")
}

func (w *change) xattr(o *Op) *Reply {
	n := w.inode(o.Ino)
	if n == nil {
		return fail(syscall.ENOENT)
	}
	_, have := n.Xattrs.Get(o.Name)
	n = edit(n)
	if o.Kind == Removexattr {
		if !have {
			return fail(noAttribute)
		}
		n.Xattrs = n.Xattrs.Delete(o.Name)
	} else {
		total := len(o.Name) + len(o.Name2)
		n.Xattrs.All(func(k, v string) bool {
			if k != o.Name {
				total += len(k) + len(v)
			}
			return true
		})
		switch {
		case o.Name == "" || len(o.Name) > maxName:
			return fail(syscall.ERANGE)
		case total > maxXattr:
			return fail(syscall.ENOSPC)
		case have && o.Flags&1 != 0: // XATTR_CREATE
			return fail(syscall.EEXIST)
		case !have && o.Flags&2 != 0: // XATTR_REPLACE
			return fail(noAttribute)
		}
		n.Xattrs = n.Xattrs.Set(o.Name, o.Name2)
	}
	n.Ctime = w.Now
	w.put(n)
	return &Reply{}
}

// opened counts the session among those that have the inode open.
func (w *change) opened(n *Inode) {
	if _, ok := w.session.Opens.Get(n.Ino); ok {
		return
	}
	s := *w.session
	s.Opens = s.Opens.Set(n.Ino, 1)
	w.session = &s
	n = edit(n)
	n.Opens++
	w.put(n)
}

func (w *change) open(o *Op) *Reply {
	n := w.inode(o.Ino)
	if n == nil {
		return fail(syscall.ENOENT)
	}
	was := n.DataVer
	if o.Flags&Truncate != 0 && n.Mode&TypeMask == File {
		n = edit(n)
		if e := w.resize(n, 0); e != 0 {
			return fail(e)
		}
		if o.Valid&KillPriv != 0 {
			killPriv(n)
		}
		n.Mtime, n.Ctime = w.Now, w.Now
		w.put(n)
	}
	w.opened(n)
	p := w.attr(n.Ino)
	p.Was = was
	return p
}

func (w *change) close(o *Op) *Reply {
	closed(&w.State, w.Session, &w.session, o.Ino, w.dropUnused)
	return &Reply{}
}

// closed takes a session from those that have an inode open or locked.
func closed(s *State, id SessionID, session **Session, ino uint64, drop func(*Inode)) {
	after := **session
	after.Opens, after.Locked = after.Opens.Delete(ino), after.Locked.Delete(ino)
	_, open := (*session).Opens.Get(ino)
	*session = &after
	n, _ := s.Inodes.Get(ino)
	if n == nil {
		return
	}
	n = edit(n)
	n.Locks = nil
	for _, l := range mustInode(s, ino).Locks {
		if l.Session != id {
			n.Locks = append(n.Locks, l)
		}
	}
	if open {
		n.Opens--
	}
	s.Inodes = s.Inodes.Set(ino, n)
	drop(n)
}

func mustInode(s *State, ino uint64) *Inode { n, _ := s.Inodes.Get(ino); return n }

func (w *change) lockOf(o *Op) Lock {
	l := Lock{Session: w.Session, Owner: o.Owner, Start: o.Off, End: o.Len, Type: o.Type, PID: o.PID, Flock: o.Flags&Flock != 0}
	if l.Flock {
		l.Start, l.End = 0, ^uint64(0)
	}
	return l
}

func (w *change) lock(o *Op) *Reply {
	n := w.inode(o.Ino)
	l := w.lockOf(o)
	switch {
	case n == nil:
		return fail(syscall.ENOENT)
	case l.Type > NoLock || l.Start > l.End:
		return fail(syscall.EINVAL)
	case l.Type != NoLock && n.InTheWay(&l) != nil:
		return fail(syscall.EAGAIN)
	}
	return w.relock(n, locked(n.Locks, l))
}

// unlock takes every lock of one owner from an inode, as when a program closes a file.
func (w *change) unlock(o *Op) *Reply {
	n := w.inode(o.Ino)
	if n == nil {
		return &Reply{}
	}
	return w.relock(n, locked(n.Locks, Lock{Session: w.Session, Owner: o.Owner, End: ^uint64(0), Type: NoLock, Flock: o.Flags&Flock != 0}))
}

func (w *change) relock(n *Inode, locks []Lock) *Reply {
	if len(locks) > maxLocks && len(locks) > len(n.Locks) {
		return fail(syscall.ENOLCK)
	}
	n = edit(n)
	n.Locks = locks
	w.put(n)
	mine := false
	for i := range locks {
		mine = mine || locks[i].Session == w.Session
	}
	s := *w.session
	if mine {
		s.Locked = s.Locked.Set(n.Ino, 1)
	} else {
		s.Locked = s.Locked.Delete(n.Ino)
	}
	w.session = &s
	return &Reply{}
}

// Attach is the state in which the session belongs to the machine. A session that is not there yet is made, with the
// unacknowledged answers of `as` when that is given.
func Attach(s *State, id SessionID, machine string, as *Session) *State {
	session, ok := s.Sessions.Get(id)
	if !ok {
		session = &Session{}
		if as != nil {
			session.Replies, session.Done = as.Replies, as.Done
		}
	}
	after := *session
	after.Machine = machine
	n := *s
	n.Version++
	n.Sessions = n.Sessions.Set(id, &after)
	return &n
}

// Detach is the state without the session: what it had open is closed, and its locks are free.
func Detach(s *State, id SessionID) *State {
	session, ok := s.Sessions.Get(id)
	if !ok {
		return s
	}
	n := *s
	drop := func(i *Inode) {
		if i.Nlink == 0 && i.Opens == 0 {
			n.Bytes -= i.Blocks * 512
			n.Inodes = n.Inodes.Delete(i.Ino)
		}
	}
	now := session
	each := func(ino uint64, _ uint32) bool { closed(&n, id, &now, ino, drop); return true }
	session.Opens.All(each)
	session.Locked.All(each)
	n.Version++
	n.Sessions = n.Sessions.Delete(id)
	return &n
}

// Alone is the state as a branch for one session begins with: the other sessions belong to machines that stay behind.
func Alone(s *State, id SessionID) *State {
	var others []SessionID
	s.Sessions.All(func(k SessionID, _ *Session) bool {
		if k != id {
			others = append(others, k)
		}
		return true
	})
	for _, other := range others {
		s = Detach(s, other)
	}
	return s
}
