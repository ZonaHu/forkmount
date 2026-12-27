package fuse

import (
	"context"
	"encoding/binary"
	"errors"
	"sync"
	"syscall"

	"forkmount/internal/client"
	"forkmount/internal/fs"
	"forkmount/internal/wire"
)

// The errors by Linux's numbers.
const (
	eNOENT  int32 = 2
	eIO     int32 = 5
	eAGAIN  int32 = 11
	eINVAL  int32 = 22
	eRANGE  int32 = 34
	eNOSYS  int32 = 38
	eOPNOT  int32 = 95
	eSTALE  int32 = 116
	oEXCL         = 0o200
	oTRUNC        = 0o1000
	oAPPEND       = 0o2000
)

// device is the kernel's end: each read is one request, and each write one answer.
type device interface {
	read(b []byte) (int, error)
	write(head, data []byte) error
}

var errUnmounted = errors.New("the mount is gone")

// node is what the mount knows of an inode.
type node struct {
	opens int
	// held says that the server has this mount among those that have the file open.
	held bool
	// locks says that a program may have locks on it.
	locks bool
	// What the kernel was last told of the file's data.
	dataVer, size uint64
	mtime         int64
}

// Mount serves one mount.
type Mount struct {
	c   *client.Client
	dev device

	mu      sync.Mutex
	nodes   map[uint64]*node
	dirs    map[uint64]*listing
	lastDir uint64
	doing   map[uint64]context.CancelFunc
}

// listing is a directory as one opendir reads it.
type listing struct {
	mu     sync.Mutex
	parent uint64
	names  []fs.Entry
	whole  bool
}

func newMount(c *client.Client, dev device) *Mount {
	return &Mount{c: c, dev: dev, nodes: map[uint64]*node{}, dirs: map[uint64]*listing{}, doing: map[uint64]context.CancelFunc{}}
}

const readSize = wire.MaxData + pageSize

// serve answers the kernel until the mount is gone.
func (m *Mount) serve() error {
	free := sync.Pool{New: func() any { b := make([]byte, readSize); return &b }}
	b := free.Get().(*[]byte)
	for {
		n, err := m.dev.read(*b)
		switch {
		case errors.Is(err, errUnmounted):
			return nil
		case errors.Is(err, syscall.EINTR) || errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.ENOENT):
			continue // ENOENT: the program that asked was killed before this read it
		case err != nil:
			return err
		case n < headerIn:
			return errors.New("a request without a header")
		}
		h := readHeader(*b)
		request, back := (*b)[headerIn:n], func() {}
		if n <= 64<<10 {
			request = append(make([]byte, 0, n), request...)
		} else {
			whole := b
			back = func() { free.Put(whole) }
			b = free.Get().(*[]byte)
		}
		switch h.op {
		case opForget:
			m.forget(h.ino)
		case opBatchForget:
			i := in{request}
			for count := i.u64() & 0xffffffff; count > 0; count-- {
				m.forget(i.u64())
				i.skip(8)
			}
		case opInterrupt:
			i := in{request}
			m.mu.Lock()
			stop := m.doing[i.u64()]
			m.mu.Unlock()
			if stop != nil {
				stop()
			}
		case opInit:
			m.init(h, request)
		case opDestroy:
			m.answer(h, nil, nil)
		case opRelease:
			// Before anything that the kernel asks next: a program that closed a file may ask for its lock at once.
			m.release(h, request)
		default:
			ctx, stop := context.WithCancel(context.Background())
			m.mu.Lock()
			m.doing[h.unique] = stop
			m.mu.Unlock()
			go func() {
				o, data, errno := m.do(ctx, h, request)
				m.mu.Lock()
				delete(m.doing, h.unique)
				m.mu.Unlock()
				stop()
				if errno != 0 {
					m.fail(h, errno)
				} else {
					m.answer(h, o, data)
				}
				back()
			}()
		}
	}
}

func (m *Mount) answer(h header, o *out, data []byte) {
	if o == nil {
		o = newOut(0)
	}
	binary.LittleEndian.PutUint32(o.b, uint32(len(o.b)+len(data)))
	binary.LittleEndian.PutUint64(o.b[8:], h.unique)
	m.dev.write(o.b, data) // it only fails when nobody waits for it any more
}

func (m *Mount) fail(h header, errno int32) {
	o := newOut(0)
	binary.LittleEndian.PutUint32(o.b[4:], uint32(-errno))
	m.answer(h, o, nil)
}

func (m *Mount) init(h header, b []byte) {
	i := in{b}
	major, minor, ahead, flags := i.u32(), i.u32(), i.u32(), i.u32()
	more := uint32(0)
	if flags&initExt != 0 {
		more = i.u32()
	}
	if major != 7 || minor < 31 {
		m.fail(h, 71) // EPROTO
		return
	}
	o := newOut(64).u32(7, 31, ahead, flags&wanted).u16(64, 48).u32(wire.MaxData, 1).u16(wire.MaxData/pageSize, 0).u32(more&mapDirect, 0)
	o.b = append(o.b, make([]byte, headerOut+64-len(o.b))...)
	m.answer(h, o, nil)
}

// node is called with mu held.
func (m *Mount) node(ino uint64) *node {
	n := m.nodes[ino]
	if n == nil {
		n = &node{}
		m.nodes[ino] = n
	}
	return n
}

func (m *Mount) forget(ino uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if n := m.nodes[ino]; n != nil && n.opens == 0 {
		delete(m.nodes, ino)
	}
}

// tell is called before the kernel gets a file's attributes. The kernel drops what it has cached of a file when its
// size or its mtime are not what they were. A program can set an mtime back, and then this has to say so.
func (m *Mount) tell(a *fs.Attr) {
	if a.Mode&fs.TypeMask != fs.File {
		return
	}
	m.mu.Lock()
	n := m.node(a.Ino)
	unseen := n.dataVer != 0 && n.dataVer != a.DataVer && n.size == a.Size && n.mtime == a.Mtime
	m.mu.Unlock()
	if unseen {
		m.invalidate(a.Ino)
	}
	m.mu.Lock()
	n = m.node(a.Ino)
	n.dataVer, n.size, n.mtime = a.DataVer, a.Size, a.Mtime
	m.mu.Unlock()
}

// invalidate has the kernel drop what it has cached of a file. It waits for pages that are being read or written, so
// nothing that they wait for may be held here.
func (m *Mount) invalidate(ino uint64) {
	o := newOut(24).u64(ino, 0, 0)
	binary.LittleEndian.PutUint32(o.b, uint32(len(o.b)))
	binary.LittleEndian.PutUint32(o.b[4:], 2) // FUSE_NOTIFY_INVAL_INODE
	m.dev.write(o.b, nil)
}

// gone is the error of an operation on an inode, which is not about a name. When the inode is not there, another machine
// has put something else in its place, and ESTALE makes the kernel look the path up again.
func gone(errno int32) int32 {
	if errno == eNOENT {
		return eSTALE
	}
	return errno
}

// open counts a program among those that have the file open here, and tells the server when it is the first.
func (m *Mount) open(ctx context.Context, ino uint64, flags uint32, kill bool) (*fs.Attr, int32) {
	o := &fs.Op{Kind: fs.Open, Ino: ino}
	m.mu.Lock()
	n := m.node(ino)
	n.opens++
	if flags&oTRUNC != 0 {
		o.Flags = fs.Truncate
		if kill {
			o.Valid = fs.KillPriv
		}
	} else if n.held {
		o.Kind = fs.Getattr
	}
	// Asked for with mu held, as the last close is: the server gets them in the order that this counted them in.
	wait := m.c.Go(o)
	m.mu.Unlock()
	p := wait(context.WithoutCancel(ctx))
	m.mu.Lock()
	defer m.mu.Unlock()
	if p.Errno != 0 {
		n.opens--
		return nil, gone(p.Errno)
	}
	n.held = true
	return p.Attr, 0
}

func (m *Mount) release(h header, b []byte) {
	i := in{b}
	i.skip(8)
	_, flags, owner := i.u32(), i.u32(), i.u64()
	var waits []func(context.Context) *fs.Reply
	m.mu.Lock()
	n := m.node(h.ino)
	n.opens--
	if n.opens <= 0 {
		n.opens, n.held, n.locks = 0, false, false
		waits = append(waits, m.c.Go(&fs.Op{Kind: fs.Close, Ino: h.ino}))
	} else if flags&2 != 0 { // FUSE_RELEASE_FLOCK_UNLOCK
		waits = append(waits, m.c.Go(&fs.Op{Kind: fs.Unlock, Ino: h.ino, Owner: owner, Flags: fs.Flock}))
	}
	m.mu.Unlock()
	go func() {
		for _, wait := range waits {
			wait(context.Background())
		}
		m.answer(h, nil, nil)
	}()
}

// do answers one request.
func (m *Mount) do(ctx context.Context, h header, b []byte) (*out, []byte, int32) {
	i := in{b}
	// ask does an operation on the request's inode.
	ask := func(o *fs.Op) *fs.Reply {
		o.Ino = h.ino
		return m.c.Do(ctx, o)
	}
	entry := func(p *fs.Reply) (*out, []byte, int32) {
		if p.Errno != 0 {
			return nil, nil, p.Errno
		}
		m.tell(p.Attr)
		return newOut(128).entry(p.Attr), nil, 0
	}
	attr := func(p *fs.Reply) (*out, []byte, int32) {
		if p.Errno != 0 {
			return nil, nil, gone(p.Errno)
		}
		m.tell(p.Attr)
		return newOut(104).u64(0).u32(0, 0).attr(p.Attr), nil, 0
	}
	done := func(p *fs.Reply) (*out, []byte, int32) { return nil, nil, p.Errno }
	switch h.op {
	case opLookup:
		return entry(ask(&fs.Op{Kind: fs.Lookup, Name: i.str()}))
	case opGetattr:
		return attr(ask(&fs.Op{Kind: fs.Getattr}))
	case opSetattr:
		return attr(ask(setattr(&i)))
	case opReadlink:
		p := ask(&fs.Op{Kind: fs.Readlink})
		return newOut(0), p.Data, p.Errno
	case opSymlink:
		name := i.str()
		return entry(ask(&fs.Op{Kind: fs.Symlink, Name: name, Name2: i.str(), UID: h.uid, GID: h.gid}))
	case opMknod:
		o := &fs.Op{Kind: fs.Mknod, UID: h.uid, GID: h.gid, Mode: i.u32(), Rdev: i.u32()}
		i.skip(8)
		o.Name = i.str()
		return entry(ask(o))
	case opMkdir:
		o := &fs.Op{Kind: fs.Mkdir, UID: h.uid, GID: h.gid, Mode: i.u32()}
		i.skip(4)
		o.Name = i.str()
		return entry(ask(o))
	case opUnlink:
		return done(ask(&fs.Op{Kind: fs.Unlink, Name: i.str()}))
	case opRmdir:
		return done(ask(&fs.Op{Kind: fs.Rmdir, Name: i.str()}))
	case opRename, opRename2:
		o := &fs.Op{Kind: fs.Rename, Ino2: i.u64()}
		if h.op == opRename2 {
			o.Flags = i.u32()
			i.skip(4)
		}
		o.Name = i.str()
		o.Name2 = i.str()
		return done(ask(o))
	case opLink:
		o := &fs.Op{Kind: fs.Link, Ino: i.u64(), Ino2: h.ino}
		o.Name = i.str()
		return entry(m.c.Do(ctx, o))
	case opOpen:
		flags := i.u32()
		a, errno := m.open(ctx, h.ino, flags, i.u32()&1 != 0)
		if errno != 0 {
			return nil, nil, errno
		}
		m.mu.Lock()
		same := m.node(h.ino).dataVer == a.DataVer
		m.mu.Unlock()
		how := direct(flags)
		if same {
			how |= keepCache
		}
		return newOut(16).u64(0).u32(how, 0), nil, 0
	case opCreate:
		return m.create(ctx, h, &i)
	case opRead:
		i.skip(8)
		o := &fs.Op{Kind: fs.Read, Off: i.u64(), Len: uint64(i.u32())}
		p := ask(o)
		return newOut(0), p.Data, gone(p.Errno)
	case opWrite:
		return m.write(ctx, h, &i)
	case opStatfs:
		p := ask(&fs.Op{Kind: fs.Statfs})
		used, limit := p.Was/pageSize, p.N/pageSize
		return newOut(80).u64(limit, limit-min(used, limit), limit-min(used, limit), 0, 0).
			u32(pageSize, 255, pageSize, 0, 0, 0, 0, 0, 0, 0), nil, p.Errno
	case opFsync, opFsyncdir:
		return done(ask(&fs.Op{Kind: fs.Fsync}))
	case opSetxattr:
		size, flags := i.u32(), i.u32()
		o := &fs.Op{Kind: fs.Setxattr, Flags: flags, Name: i.str()}
		o.Name2 = string(i.b[:size])
		if refused(o.Name) {
			return nil, nil, eOPNOT
		}
		return done(ask(o))
	case opGetxattr, opListxattr:
		size := i.u32()
		i.skip(4)
		o := &fs.Op{Kind: fs.Listxattr}
		if h.op == opGetxattr {
			o.Kind, o.Name = fs.Getxattr, i.str()
			if refused(o.Name) {
				return nil, nil, eOPNOT
			}
		}
		p := ask(o)
		switch {
		case p.Errno != 0:
			return nil, nil, gone(p.Errno)
		case size == 0:
			return newOut(8).u32(uint32(len(p.Data)), 0), nil, 0
		case int(size) < len(p.Data):
			return nil, nil, eRANGE
		}
		return newOut(0), p.Data, 0
	case opRemovexattr:
		return done(ask(&fs.Op{Kind: fs.Removexattr, Name: i.str()}))
	case opFlush:
		i.skip(16)
		m.mu.Lock()
		locks := m.node(h.ino).locks
		m.mu.Unlock()
		if !locks {
			return nil, nil, 0
		}
		return done(ask(&fs.Op{Kind: fs.Unlock, Owner: i.u64()}))
	case opOpendir:
		m.mu.Lock()
		defer m.mu.Unlock()
		m.lastDir++
		m.dirs[m.lastDir] = &listing{}
		return newOut(16).u64(m.lastDir).u32(0, 0), nil, 0
	case opReleasedir:
		m.mu.Lock()
		defer m.mu.Unlock()
		delete(m.dirs, i.u64())
		return nil, nil, 0
	case opReaddir:
		return m.readdir(ctx, h, &i)
	case opGetlk, opSetlk, opSetlkw:
		return m.lock(ctx, h, &i)
	case opFallocate:
		i.skip(8)
		o := &fs.Op{Kind: fs.Fallocate, Off: i.u64(), Len: i.u64(), Flags: i.u32()}
		p := ask(o)
		return nil, nil, gone(p.Errno)
	case opLseek:
		i.skip(8)
		p := ask(&fs.Op{Kind: fs.Seek, Off: i.u64(), Flags: i.u32()})
		return newOut(8).u64(p.N), nil, gone(p.Errno)
	case opCopyFileRange:
		i.skip(8)
		o := &fs.Op{Kind: fs.CopyRange, Off: i.u64(), Ino2: i.u64()}
		i.skip(8)
		o.Off2, o.Len = i.u64(), i.u64()
		p := ask(o)
		return newOut(8).u32(uint32(p.N), 0), nil, gone(p.Errno)
	}
	return nil, nil, eNOSYS
}

// refused says which attributes are not kept. The kernel would take ACLs for its own to enforce, and does not here.
func refused(name string) bool {
	return name == "system.posix_acl_access" || name == "system.posix_acl_default"
}

func setattr(i *in) *fs.Op {
	valid := i.u32()
	i.skip(12)
	o := &fs.Op{Kind: fs.Setattr, Len: i.u64()}
	i.skip(8)
	atime, mtime := i.u64(), i.u64()
	i.skip(8)
	o.Atime, o.Mtime = nanos(atime, i.u32()), nanos(mtime, i.u32())
	i.skip(4)
	o.Mode = i.u32()
	i.skip(4)
	o.UID, o.GID = i.u32(), i.u32()
	for bit, set := range map[uint32]uint32{1 << 0: fs.SetMode, 1 << 1: fs.SetUID, 1 << 2: fs.SetGID, 1 << 3: fs.SetSize,
		1 << 4: fs.SetAtime, 1 << 5: fs.SetMtime, 1 << 7: fs.SetAtimeNow, 1 << 8: fs.SetMtimeNow, 1 << 11: fs.KillPriv} {
		if valid&bit != 0 {
			o.Valid |= set
		}
	}
	return o
}

// direct says that a file is opened for appending. With its cache, the kernel would send what a program writes at once in
// two pieces when it crosses the end of a page, and what another machine appends could come between them.
func direct(flags uint32) uint32 {
	if flags&oAPPEND != 0 {
		return directIO
	}
	return 0
}

func (m *Mount) create(ctx context.Context, h header, i *in) (*out, []byte, int32) {
	flags, mode := i.u32(), i.u32()
	i.skip(4)
	kill := i.u32()&1 != 0
	o := &fs.Op{Kind: fs.Create, Ino: h.ino, Mode: mode, UID: h.uid, GID: h.gid, Name: i.str()}
	if flags&oEXCL != 0 {
		o.Flags = fs.NoReplace
	}
	if flags&oTRUNC != 0 {
		o.Valid = fs.Truncate
		if kill {
			o.Valid |= fs.KillPriv
		}
	}
	p := m.c.Do(ctx, o)
	if p.Errno != 0 {
		return nil, nil, p.Errno
	}
	a := p.Attr
	if p.Was != 0 {
		// Another machine made it first. A program here may have had it open since, and closed it.
		var errno int32
		if a, errno = m.open(ctx, a.Ino, 0, false); errno != 0 {
			return nil, nil, errno
		}
	} else {
		m.mu.Lock()
		n := m.node(a.Ino)
		n.opens++
		n.held = true
		m.mu.Unlock()
	}
	m.tell(a)
	return newOut(144).entry(a).u64(0).u32(direct(flags), 0), nil, 0
}

func (m *Mount) write(ctx context.Context, h header, i *in) (*out, []byte, int32) {
	i.skip(8)
	o := &fs.Op{Kind: fs.Write, Ino: h.ino, Off: i.u64()}
	size, how := i.u32(), i.u32()
	i.skip(8)
	flags := i.u32()
	i.skip(4)
	o.Data = i.b[:size]
	const fromCache, kill = 1, 4
	if how&kill != 0 {
		o.Valid = fs.KillPriv
	}
	if flags&oAPPEND != 0 && how&fromCache == 0 {
		// This kernel's idea of where the file ends can be old. The server knows.
		o.Flags = fs.Append
	}
	p := m.c.Do(ctx, o)
	return newOut(8).u32(uint32(p.N), 0), nil, gone(p.Errno)
}

// A directory's names, and first . and .., have the numbers of their places in the listing.
func (m *Mount) readdir(ctx context.Context, h header, i *in) (*out, []byte, int32) {
	fh, at, size := i.u64(), i.u64(), int(i.u32())
	m.mu.Lock()
	l := m.dirs[fh]
	m.mu.Unlock()
	if l == nil {
		return nil, nil, eINVAL
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if at == 0 {
		l.names, l.whole, l.parent = nil, false, 0
	}
	o := newOut(size)
	for ; ; at++ {
		if at >= uint64(len(l.names))+2 && l.whole {
			return o, nil, 0
		}
		if at >= uint64(len(l.names))+2 || l.parent == 0 {
			const many = 1024
			more := &fs.Op{Kind: fs.Readdir, Ino: h.ino, Len: many}
			if len(l.names) > 0 {
				more.Name = l.names[len(l.names)-1].Name
			}
			p := m.c.Do(ctx, more)
			if p.Errno != 0 {
				return nil, nil, p.Errno
			}
			l.names, l.whole, l.parent = append(l.names, p.Entries...), len(p.Entries) < many, max(p.N, 1)
			if at >= uint64(len(l.names))+2 {
				return o, nil, 0
			}
		}
		e := fs.Entry{Name: ".", Ino: h.ino, Type: fs.Dir}
		switch {
		case at == 1:
			e = fs.Entry{Name: "..", Ino: l.parent, Type: fs.Dir}
		case at > 1:
			e = l.names[at-2]
		}
		if !o.dirent(size, e.Ino, at+1, e.Type, e.Name) {
			return o, nil, 0
		}
	}
}

func (m *Mount) lock(ctx context.Context, h header, i *in) (*out, []byte, int32) {
	i.skip(8)
	o := &fs.Op{Kind: fs.Setlk, Ino: h.ino, Owner: i.u64(), Off: i.u64(), Len: i.u64(), Type: i.u32(), PID: i.u32()}
	if i.u32()&1 != 0 {
		o.Flags = fs.Flock
	}
	if h.op == opGetlk {
		o.Kind = fs.Getlk
		p := m.c.Do(ctx, o)
		if p.Errno != 0 {
			return nil, nil, gone(p.Errno)
		}
		if p.Lock == nil {
			return newOut(24).u64(0, 0).u32(fs.NoLock, 0), nil, 0
		}
		return newOut(24).u64(p.Lock.Start, p.Lock.End).u32(p.Lock.Type, p.Lock.PID), nil, 0
	}
	if h.op == opSetlkw {
		o.Flags |= fs.Wait
	}
	if o.Type != fs.NoLock && o.Flags&fs.Flock == 0 {
		m.mu.Lock()
		m.node(h.ino).locks = true
		m.mu.Unlock()
	}
	return nil, nil, gone(m.c.Do(ctx, o).Errno)
}
