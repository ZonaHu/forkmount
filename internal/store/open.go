package store

import (
	"cmp"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"

	"forkmount/internal/fs"
	"forkmount/internal/pmap"
)

func sum(b []byte) uint32 { return crc32.Checksum(b, castagnoli) }

// Open reads a volume, or makes it when there is none in the directory.
func Open(opt Options) (*Volume, error) {
	opt.fill()
	if err := os.MkdirAll(opt.Dir, 0o700); err != nil {
		return nil, err
	}
	v := &Volume{opt: opt, branches: map[uint64]*Branch{}, holds: map[uint64]*Hold{}, starts: map[started]Place{},
		lastData: fs.Root}
	v.still = sync.NewCond(&v.mu)
	v.spaces = &spaces{limit: opt.Limit, log: v.logEnd.Load}
	var err error
	if v.lock, err = os.OpenFile(v.file("lock"), os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(v.lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		v.lock.Close()
		return nil, fmt.Errorf("another server has %s: %w", opt.Dir, err)
	}
	if v.data, err = os.OpenFile(v.file("data"), os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		v.lock.Close()
		return nil, err
	}
	if err = v.recover(); err != nil {
		v.data.Close()
		v.lock.Close()
		if v.log != nil {
			v.log.Close()
		}
		return nil, fmt.Errorf("%s: %w", opt.Dir, err)
	}
	return v, nil
}

// numbered are the files of one kind in the directory, by the log position in their names, lowest first.
func (v *Volume) numbered(kind string) ([]uint64, error) {
	names, err := filepath.Glob(v.file(kind + ".*"))
	var out []uint64
	for _, name := range names {
		var at uint64
		if _, err := fmt.Sscanf(filepath.Base(name), kind+".%016x", &at); err == nil && !strings.HasSuffix(name, ".new") {
			out = append(out, at)
		}
	}
	slices.Sort(out)
	return out, err
}

func numberedName(kind string, at uint64) string { return fmt.Sprintf("%s.%016x", kind, at) }

func (v *Volume) recover() error {
	checkpoints, err := v.numbered("checkpoint")
	if err != nil {
		return err
	}
	logs, err := v.numbered("log")
	if err != nil {
		return err
	}
	if len(checkpoints) == 0 {
		// A volume begins with a checkpoint. Without one but with a log, something took it away.
		if len(logs) > 0 {
			return errors.New("there is a log and no checkpoint")
		}
		return v.create()
	}
	start := checkpoints[len(checkpoints)-1]
	if err := v.readCheckpoint(start); err != nil {
		return fmt.Errorf("checkpoint %x: %w", start, err)
	}
	v.logEnd.Store(start)
	logs = slices.DeleteFunc(logs, func(at uint64) bool { return at < start })
	// Two logs are there when the server ended while it wrote a checkpoint: the second begins where the first ends.
	type file struct {
		start uint64
		b     []byte
		recs  []*record
		ends  []int
	}
	var files []file
	at := start
	mark := uint64(0)
	for _, l := range logs {
		if l != at {
			break
		}
		f := file{start: l}
		if f.b, err = os.ReadFile(v.file(numberedName("log", l))); err != nil {
			return err
		}
		for off := 0; ; {
			r, n, ok := next(f.b[off:])
			if !ok {
				break
			}
			off += n
			at = l + uint64(off)
			f.recs, f.ends = append(f.recs, r), append(f.ends, off)
			if r.kind == recMark {
				mark = r.version
			}
		}
		files = append(files, f)
	}
	floors := map[uint64]uint64{}
	end, lastLog := start, start
	whole := true
	for _, f := range files {
		if !whole || f.start != end {
			break
		}
		lastLog = f.start
		for i, r := range f.recs {
			position := f.start
			if i > 0 {
				position += uint64(f.ends[i-1])
			}
			if position >= mark && !v.arrived(r) {
				whole = false
				break
			}
			if err := v.replay(r, floors); err != nil {
				return fmt.Errorf("log %x, record %d: %w", f.start, i, err)
			}
			end = f.start + uint64(f.ends[i])
		}
	}
	v.logStart = lastLog
	v.logEnd.Store(end)
	if v.log, err = os.OpenFile(v.file(numberedName("log", lastLog)), os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		return err
	}
	info, err := v.log.Stat()
	if err != nil {
		return err
	}
	cut := info.Size() > int64(end-lastLog)
	if err := v.log.Truncate(int64(end - lastLog)); err != nil {
		return err
	}
	for _, l := range logs {
		if l > lastLog {
			cut = true
			if err := os.Remove(v.file(numberedName("log", l))); err != nil {
				return err
			}
		}
	}
	for _, b := range v.branches {
		// Older ones were given up before the crash, and what they had may have been written over.
		b.recent = slices.DeleteFunc(b.recent, func(s *fs.State) bool { return s.Version < floors[b.ID] })
	}
	for _, h := range v.holds {
		h.unsure = h.Open
	}
	v.spaces.found(v.reached())
	if cut || v.boot != v.opt.Boot {
		if err := v.take(&record{kind: recEpoch, name: v.opt.Boot}); err != nil {
			return err
		}
	}
	// Twice: what is there now has to be on the disk, and the mark that says so too, before any space is given away.
	if err := v.sync(true); err != nil {
		return err
	}
	return v.sync(true)
}

// arrived says whether the data that came with a change is in the data file.
func (v *Volume) arrived(r *record) bool {
	for _, p := range r.puts {
		b := make([]byte, p.len)
		if _, err := v.data.ReadAt(b, int64(p.at.off)); err != nil || sum(b) != p.sum {
			return false
		}
	}
	return true
}

func (v *Volume) replay(r *record, floors map[uint64]uint64) error {
	v.lastNow = max(v.lastNow, r.now)
	switch r.kind {
	case recMark:
		v.mark = r.version
		for i := 0; i+1 < len(r.list); i += 2 {
			floors[r.list[i]] = r.list[i+1]
		}
		return nil
	case recChange:
		b := v.branches[r.branch]
		if b == nil {
			return ErrNoBranch
		}
		c := &fs.Change{Session: r.session, Request: r.request, Done: r.done, Now: r.now, Op: r.op}
		for _, p := range r.puts {
			c.Put = append(c.Put, fs.Extent{In: &fs.Space{Off: p.at.off, Len: p.at.len}, Len: p.len})
		}
		v.lastData++
		next, p := fs.Apply(b.Head(), c, v.lastData)
		if p.Errno != 0 {
			return fmt.Errorf("a change that was made cannot be made again: error %d", p.Errno)
		}
		v.publish(b, next)
		return nil
	}
	return v.step(r)
}

// each calls f for every version that is kept.
func (v *Volume) each(f func(*fs.State)) {
	for _, b := range v.branches {
		f(b.Base)
		f(b.Merged)
		for _, s := range b.recent {
			f(s)
		}
		f(b.Head())
	}
	for _, h := range v.holds {
		for _, s := range h.states {
			f(s)
		}
	}
}

// reached finds all space that a version leads to, and has it come back when none does.
func (v *Volume) reached() []region {
	inodes := map[*pmap.Node[uint64, *fs.Inode]]bool{}
	extents := map[*pmap.Node[uint64, fs.Extent]]bool{}
	spaces := map[*fs.Space]bool{}
	var ofFile func(n *pmap.Node[uint64, fs.Extent])
	ofFile = func(n *pmap.Node[uint64, fs.Extent]) {
		if n != nil && !extents[n] {
			extents[n] = true
			spaces[n.V.In] = true
			ofFile(n.L)
			ofFile(n.R)
		}
	}
	var ofFolder func(n *pmap.Node[uint64, *fs.Inode])
	ofFolder = func(n *pmap.Node[uint64, *fs.Inode]) {
		if n != nil && !inodes[n] {
			inodes[n] = true
			ofFile(n.V.Extents.Root)
			ofFolder(n.L)
			ofFolder(n.R)
		}
	}
	v.each(func(s *fs.State) { ofFolder(s.Inodes.Root) })
	var out []region
	for s := range spaces {
		out = append(out, region{s.Off, s.Len})
		v.spaces.track(s)
	}
	slices.SortFunc(out, func(a, b region) int { return cmp.Compare(a.off, b.off) })
	return out
}

func (v *Volume) create() error {
	v.boot = v.opt.Boot
	if err := v.step(&record{kind: recBranch, branch: Main, name: "main", now: v.now()}); err != nil {
		return err
	}
	if err := v.writeCheckpoint(0, v.snapshot()); err != nil {
		return err
	}
	var err error
	if v.log, err = os.OpenFile(v.file(numberedName("log", 0)), os.O_CREATE|os.O_RDWR, 0o600); err != nil {
		return err
	}
	return v.syncDir()
}

func (v *Volume) syncDir() error {
	d, err := os.Open(v.opt.Dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// Checkpoint writes all that is kept to a new file and begins a new log, so that the old one can go. The volume can
// change while it writes: what it writes does not.
func (v *Volume) Checkpoint() error {
	v.syncing.Lock()
	defer v.syncing.Unlock()
	if err := v.syncHeld(); err != nil {
		return err
	}
	v.mu.Lock()
	at := v.logEnd.Load()
	next, err := os.OpenFile(v.file(numberedName("log", at)), os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err == nil && at == v.logStart {
		next.Close() // nothing has happened since the last one
		v.mu.Unlock()
		return nil
	}
	if err == nil {
		// The new log must never be there without the end of the old one.
		if err = v.log.Sync(); err == nil {
			err = v.syncDir()
		}
	}
	if err != nil {
		v.mu.Unlock()
		return err
	}
	v.log.Close()
	v.log, v.logStart = next, at
	all := v.snapshot()
	v.mu.Unlock()
	if err := v.data.Sync(); err != nil {
		return err
	}
	if err := v.writeCheckpoint(at, all); err != nil {
		return err
	}
	if err := v.syncDir(); err != nil {
		return err
	}
	for _, kind := range []string{"checkpoint", "log"} {
		old, err := v.numbered(kind)
		if err != nil {
			return err
		}
		for _, o := range old {
			if o < at {
				if err := os.Remove(v.file(numberedName(kind, o))); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
