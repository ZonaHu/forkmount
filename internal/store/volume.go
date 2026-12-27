// Package store keeps volumes: every branch of a folder, the versions that may still be asked for, and the files that
// all of this is written down in.
package store

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"forkmount/internal/fs"
)

// Main is the branch that a volume begins with.
const Main = 1

// Options say how a volume is kept.
type Options struct {
	Dir   string
	Limit uint64 // bytes of data, of all branches and versions together
	// Recent is how many of a branch's latest versions are kept, for machines captured without a word of warning.
	Recent int
	// Log is how long the log grows before all is written down anew.
	Log int64
	// Boot names this start of the host. When it changes, what was not synced may be gone.
	Boot string
	Now  func() time.Time
}

func (o *Options) fill() {
	if o.Limit == 0 {
		o.Limit = 1 << 40
	}
	if o.Recent == 0 {
		o.Recent = 4096
	}
	if o.Log == 0 {
		o.Log = 64 << 20
	}
	if o.Now == nil {
		o.Now = time.Now
	}
}

// What can be wrong with what is asked of a volume.
var (
	ErrNoBranch  = errors.New("there is no such branch")
	ErrNoVersion = errors.New("this version of the folder is not kept any more")
	ErrLost      = errors.New("the server's host crashed and lost versions that this machine has seen")
	ErrFailed    = errors.New("the volume's files cannot be written")
	ErrClosed    = errors.New("the volume is closed")
	ErrTaken     = errors.New("there is a branch of this name already")
	ErrInUse     = errors.New("machines use this branch")
	ErrFrozen    = errors.New("the volume is held still")
)

// Branch is one line of versions of a folder.
type Branch struct {
	ID      uint64
	Name    string
	Of      uint64    // the branch it was made from
	Base    *fs.State // what it began as
	Merged  *fs.State // what it was when it was last merged into that one, or else Base
	Made    time.Time
	Machine string // that it was made for, when it was made by a start from a point

	head   atomic.Pointer[fs.State]
	recent []*fs.State // the latest versions, oldest first, without the head
	wake   chan struct{}
	gone   bool
}

// Head is the branch's latest version.
func (b *Branch) Head() *fs.State { return b.head.Load() }

// Hold keeps the versions a session saw while its machine was captured.
type Hold struct {
	ID, Branch uint64
	Session    fs.SessionID
	Machine    string
	At         time.Time
	Open       bool // versions are still being added
	states     map[uint64]*fs.State
	// seen are the versions that the session was told of, each with the highest that it had said it knew by then. It is
	// nil after the server was started anew: the log does not say.
	seen map[uint64]uint64
	head uint64 // the branch's version when it began
}

// Versions are the ones it keeps.
func (h *Hold) Versions() []uint64 {
	var out []uint64
	for v := range h.states {
		out = append(out, v)
	}
	slices.Sort(out)
	return out
}

// Place is where a session belongs.
type Place struct {
	Branch  uint64
	Session fs.SessionID
}

// started is a machine that was started from another's point, by what it remembers and who it is.
type started struct {
	Place
	machine string
}

type epoch map[uint64]uint64 // the version each branch had when it began

// Volume is one folder with its branches. All its methods can be called from many goroutines.
type Volume struct {
	opt    Options
	lock   *os.File
	data   *os.File
	spaces *spaces

	mu       sync.Mutex // for all below, and held for each step from its first look until it is in the log
	still    *sync.Cond // for frozen
	frozen   bool
	log      *os.File
	logStart uint64 // the position of the log file's first byte
	logEnd   atomic.Uint64
	branches map[uint64]*Branch
	holds    map[uint64]*Hold
	starts   map[started]Place
	epochs   []epoch
	boot     string
	lastID   uint64 // of branches and holds
	lastData uint64 // the last DataVer given
	lastNow  int64
	failed   error

	syncing sync.Mutex // one sync, or one checkpoint, at a time
	synced  uint64
	mark    uint64
	onDisk  func() // for tests: called when all that was written before is on the disk
}

// now is the time, and never the same twice: a file's mtime is how a kernel finds out that the file was changed.
func (v *Volume) now() int64 {
	v.lastNow = max(v.lastNow+1, v.opt.Now().UnixNano())
	return v.lastNow
}

// commit writes a step down. When that fails, the volume takes no more: what is in memory and what would be read back
// must not part.
func (v *Volume) commit(r *record) error {
	if v.failed != nil {
		return v.failed
	}
	b := r.frame()
	end := v.logEnd.Load()
	if _, err := v.log.WriteAt(b, int64(end-v.logStart)); err != nil {
		v.failed = fmt.Errorf("%w: %v", ErrFailed, err)
		return v.failed
	}
	v.logEnd.Store(end + uint64(len(b)))
	return nil
}

// moving waits until the volume may change. It is called, and answers, with mu held.
func (v *Volume) moving() {
	for v.frozen {
		v.still.Wait()
	}
}

func (v *Volume) publish(b *Branch, s *fs.State) {
	was := b.head.Load()
	b.head.Store(s)
	b.recent = append(b.recent, was)
	if n := len(b.recent) - v.opt.Recent; n > 0 {
		if n > v.opt.Recent/4 {
			b.recent = slices.Clone(b.recent[n:])
		}
	}
	for _, h := range v.holds {
		if h.Open && h.Branch == b.ID {
			h.states[s.Version] = s
		}
	}
	close(b.wake)
	b.wake = make(chan struct{})
}

// at is a version of a branch, or nil when it is not kept.
func (v *Volume) at(b *Branch, version uint64) *fs.State {
	if s := b.Head(); s.Version == version {
		return s
	}
	if n := len(b.recent); n > 0 && version >= b.recent[0].Version && version <= b.recent[n-1].Version {
		return b.recent[version-b.recent[0].Version]
	}
	if b.Base != nil && b.Base.Version == version {
		return b.Base
	}
	for _, h := range v.holds {
		if h.Branch == b.ID && h.states[version] != nil {
			return h.states[version]
		}
	}
	return nil
}

// Branch finds one by its number.
func (v *Volume) Branch(id uint64) *Branch {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.branches[id]
}

// Named finds a branch by its name, or by its number written as one.
func (v *Volume) Named(name string) *Branch {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.named(name)
}

func (v *Volume) named(name string) *Branch {
	for _, b := range v.branches {
		if b.Name == name || fmt.Sprint(b.ID) == name {
			return b
		}
	}
	return nil
}

// Branches are all of them, oldest first.
func (v *Volume) Branches() []*Branch {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []*Branch
	for _, b := range v.branches {
		out = append(out, b)
	}
	slices.SortFunc(out, func(a, b *Branch) int { return int(a.ID) - int(b.ID) })
	return out
}

// Changed is closed at the branch's next change.
func (v *Volume) Changed(b *Branch) <-chan struct{} {
	v.mu.Lock()
	defer v.mu.Unlock()
	return b.wake
}

// Used is how much of the data file is taken, and how much may be.
func (v *Volume) Used() (used, limit uint64) { return v.spaces.inUse(), v.opt.Limit }

// store writes data to new places in the data file.
func (v *Volume) store(b []byte, to *[]fs.Extent, puts *[]put) error {
	for len(b) > 0 {
		s, err := v.spaces.get(len(b))
		if err != nil {
			return err
		}
		n := min(len(b), int(s.Len))
		if _, err := v.data.WriteAt(b[:n], int64(s.Off)); err != nil {
			return err
		}
		*to = append(*to, fs.Extent{In: s, Len: uint32(n)})
		*puts = append(*puts, put{region{s.Off, s.Len}, uint32(n), sum(b[:n])})
		b = b[n:]
	}
	return nil
}

// reclaim looks for space that nothing leads to any more. The latest versions were kept in case someone asks for them,
// and are the first to go.
func (v *Volume) reclaim() {
	v.mu.Lock()
	for _, b := range v.branches {
		b.recent = nil
	}
	v.mu.Unlock()
	for range 2 {
		runtime.GC()
		time.Sleep(10 * time.Millisecond) // the cleanups run beside us
	}
	// The first of these puts a mark after what was freed, the second puts the mark on the disk.
	v.sync(true)
	v.sync(true)
}

var errTooBig = errors.New("the file would be too big")

// Change does one operation for a session, unless it did it before, and answers it with the version that has it.
func (v *Volume) Change(b *Branch, c *fs.Change) (*fs.Reply, uint64, error) {
	p, version, err := v.change(b, c)
	if errors.Is(err, errTooBig) {
		return fs.Fail(syscall.EFBIG), b.Head().Version, nil
	}
	if errors.Is(err, errFull) {
		v.reclaim()
		if p, version, err = v.change(b, c); errors.Is(err, errFull) {
			return fs.Fail(syscall.ENOSPC), b.Head().Version, nil
		}
	}
	return p, version, err
}

func (v *Volume) change(b *Branch, c *fs.Change) (*fs.Reply, uint64, error) {
	var middle []fs.Extent
	var middles []put
	from, to := uint64(0), uint64(0) // of the data, what are whole Blocks
	o := c.Op
	place := func() error {
		if o.Off > fs.MaxSize || o.Len > fs.MaxSize-o.Off {
			return errTooBig
		}
		from = min(-o.Off%fs.Block, o.Len)
		to = max(from, (o.Off+o.Len)&^(fs.Block-1)-min(o.Off, (o.Off+o.Len)&^(fs.Block-1)))
		return v.store(o.Data[from:to], &middle, &middles)
	}
	appends := o.Kind == fs.Write && o.Flags&fs.Append != 0
	if o.Kind == fs.Write {
		o.Len = uint64(len(o.Data))
		if !appends {
			// Before the lock, because it is the most of the work and does not depend on what the file has.
			if err := place(); err != nil {
				return nil, 0, err
			}
		}
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	v.moving()
	head := b.Head()
	if b.gone {
		return nil, 0, ErrNoBranch
	}
	if p := fs.Answered(head, c.Session, c.Request); p != nil {
		return p, head.Version, nil
	}
	var puts []put
	if o.Kind == fs.Write {
		c.Put = nil
		if n, ok := head.Inodes.Get(o.Ino); ok && o.Len > 0 {
			if appends {
				o.Off = n.Size
				if err := place(); err != nil {
					return nil, 0, err
				}
			}
			if err := v.around(n, o, from, to, middle, middles, &c.Put, &puts); err != nil {
				return nil, 0, err
			}
		}
	}
	if n, ok := head.Inodes.Get(o.Ino); ok && o.Kind == fs.Fallocate {
		c.Put = nil
		for _, at := range fs.Edges(n, o) {
			block := make([]byte, min(fs.Block, n.Size-at))
			if err := v.Read(n, at, block); err != nil {
				return nil, 0, err
			}
			o.Zeroed(at, block)
			if err := v.store(block, &c.Put, &puts); err != nil {
				return nil, 0, err
			}
		}
	}
	c.Now = v.now()
	next, p := fs.Apply(head, c, v.lastData+1)
	if p.Errno != 0 {
		return p, head.Version, nil
	}
	r := &record{kind: recChange, branch: b.ID, session: c.Session, request: c.Request, done: c.Done, now: c.Now, puts: puts, op: o}
	if err := v.commit(r); err != nil {
		return nil, 0, err
	}
	v.lastData++
	v.publish(b, next)
	return p, next.Version, nil
}

// around stores the ends of a write that are not whole Blocks, together with what the file has there.
func (v *Volume) around(n *fs.Inode, o *fs.Op, from, to uint64, middle []fs.Extent, middles []put, ext *[]fs.Extent, puts *[]put) error {
	end := o.Off + o.Len
	block := make([]byte, 0, fs.Block)
	part := func(start uint64, data []byte) error { // start and data are within one Block
		at := start &^ (fs.Block - 1)
		block = block[:start-at]
		if err := v.Read(n, at, block); err != nil {
			return err
		}
		block = append(block, data...)
		if stop := min(at+fs.Block, n.Size); start+uint64(len(data)) < stop {
			have := len(block)
			block = block[:stop-at]
			if err := v.Read(n, at+uint64(have), block[have:]); err != nil {
				return err
			}
		}
		return v.store(block, ext, puts)
	}
	if from > 0 {
		if err := part(o.Off, o.Data[:from]); err != nil {
			return err
		}
	}
	*ext, *puts = append(*ext, middle...), append(*puts, middles...)
	if to < o.Len {
		return part(end&^(fs.Block-1), o.Data[to:])
	}
	return nil
}

// Read fills b with a file's bytes from off on. What the file does not have is zeros.
func (v *Volume) Read(n *fs.Inode, off uint64, b []byte) error {
	done := 0
	zero := func(to int) {
		clear(b[done:to])
		done = to
	}
	err := n.Pieces(off, uint64(len(b)), func(at uint64, e fs.Extent) error {
		zero(int(at - off))
		piece := b[done : done+int(e.Len)]
		done += len(piece)
		if _, err := v.data.ReadAt(piece, int64(e.At())); err != nil && err != io.EOF {
			return err
		}
		return nil
	})
	zero(len(b))
	runtime.KeepAlive(n) // the space it leads to must not be given away while it is read
	return err
}

// Sync waits until all that was changed before is on the disk.
func (v *Volume) Sync() error { return v.sync(false) }

func (v *Volume) sync(always bool) error {
	want := v.logEnd.Load()
	v.syncing.Lock()
	defer v.syncing.Unlock()
	if !always && v.synced >= want {
		return nil // another one that began after our changes did it
	}
	return v.syncHeld()
}

func (v *Volume) syncHeld() error {
	v.mu.Lock()
	log, end, err := v.log, v.logEnd.Load(), v.failed
	v.mu.Unlock()
	if err != nil {
		return err
	}
	// The data first: a change that is in the log must have its data. For a change that is made meanwhile it may be the
	// other way around, and so the reader checks the sums of all that comes after the last mark.
	if err = v.data.Sync(); err == nil {
		err = log.Sync()
	}
	if v.onDisk != nil {
		v.onDisk()
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if err != nil {
		// What the disk refused once it may not report again. Nothing after this can be trusted to be there.
		v.failed = fmt.Errorf("%w: %v", ErrFailed, err)
		return v.failed
	}
	v.synced = end
	v.spaces.marked(v.mark)
	r := &record{kind: recMark, version: end}
	for _, b := range v.branches {
		floor := b.Head().Version
		if len(b.recent) > 0 {
			floor = b.recent[0].Version
		}
		r.list = append(r.list, b.ID, floor)
	}
	if err := v.commit(r); err != nil {
		return err
	}
	v.mark = end
	return nil
}

// Idle does what can be done when there is time: it gives freed space back, and writes all down anew when the log has
// become long.
func (v *Volume) Idle() error {
	if v.spaces.waiting() {
		if err := v.sync(true); err != nil {
			return err
		}
	}
	v.mu.Lock()
	long := v.logEnd.Load()-v.logStart > uint64(v.opt.Log)
	v.mu.Unlock()
	if long {
		return v.Checkpoint()
	}
	return nil
}

// Close writes all down and lets the files go.
func (v *Volume) Close() error {
	err := v.Checkpoint()
	v.syncing.Lock()
	defer v.syncing.Unlock()
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.failed == nil {
		v.failed = ErrClosed
	}
	v.log.Close()
	v.lock.Close()
	return errors.Join(err, v.data.Close())
}

func (v *Volume) file(name string) string { return filepath.Join(v.opt.Dir, name) }
