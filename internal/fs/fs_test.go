package fs

import (
	"bytes"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// disk stands for the data file.
type disk struct{ b []byte }

func (d *disk) read(n *Inode, off, length uint64) []byte {
	if off >= n.Size {
		return nil
	}
	out := make([]byte, min(length, n.Size-off))
	n.Pieces(off, length, func(at uint64, e Extent) error {
		copy(out[at-off:], d.b[e.At():e.At()+uint64(e.Len)])
		return nil
	})
	return out
}

// place stores the data of a write as package store does: whole Blocks, with what the file had around the data.
func (d *disk) place(n *Inode, off uint64, data []byte) []Extent {
	start, end := off&^(Block-1), off+uint64(len(data))
	whole := make([]byte, off-start, end-start+Block)
	copy(whole, d.read(n, start, off-start))
	whole = append(whole, data...)
	if end%Block != 0 && end < n.Size {
		whole = append(whole, d.read(n, end, up(end)-end)...)
	}
	var out []Extent
	for len(whole) > 0 {
		piece := whole[:min(len(whole), 4*Block)]
		s := &Space{Off: uint64(len(d.b)), Len: uint32(up(uint64(len(piece))))}
		d.b = append(d.b, piece...)
		d.b = append(d.b, bytes.Repeat([]byte{0xee}, int(s.Len)-len(piece))...)
		out = append(out, Extent{s, 0, uint32(len(piece))})
		whole = whole[len(piece):]
	}
	return out
}

// model is a folder as simple as can be: paths, files with their bytes, hard links as shared pointers.
type model struct{ files map[string]*[]byte }

func (m *model) clone() *model {
	c := &model{map[string]*[]byte{}}
	same := map[*[]byte]*[]byte{}
	for k, v := range m.files {
		if v != nil && same[v] == nil {
			b := bytes.Clone(*v)
			same[v] = &b
		}
		c.files[k] = same[v]
	}
	return c
}

func (m *model) children(dir string) bool {
	for k := range m.files {
		if strings.HasPrefix(k, dir+"/") {
			return true
		}
	}
	return false
}

type harness struct {
	t   *testing.T
	d   *disk
	s   *State
	req uint64
	ver uint64
}

func (h *harness) do(o *Op) *Reply {
	h.req++
	h.ver++
	c := &Change{Session: "s", Request: h.req, Done: h.req - 1, Now: int64(h.ver), Op: o}
	if o.Kind == Write {
		n, _ := h.s.Inodes.Get(o.Ino)
		o.Len = uint64(len(o.Data))
		c.Put = h.d.place(n, o.Off, o.Data)
	}
	if n, ok := h.s.Inodes.Get(o.Ino); ok {
		for _, at := range Edges(n, o) {
			b := h.d.read(n, at, Block)
			o.Zeroed(at, b)
			c.Put = append(c.Put, h.d.place(&Inode{}, 0, b)...)
		}
	}
	next, p := Apply(h.s, c, Root+h.ver)
	h.s = next
	return p
}

func (h *harness) find(path string) (*Inode, bool) {
	n, _ := h.s.Inodes.Get(Root)
	if path == "" {
		return n, true
	}
	for part := range strings.SplitSeq(path[1:], "/") {
		e, ok := n.Entries.Get(part)
		if !ok {
			return nil, false
		}
		n, _ = h.s.Inodes.Get(e.Ino)
	}
	return n, true
}

func compare(t *testing.T, d *disk, s *State, m *model) {
	t.Helper()
	seen := map[string]bool{}
	links := map[uint64]uint32{}
	var bytes_ uint64
	var walk func(path string, n *Inode, parent uint64)
	walk = func(path string, n *Inode, parent uint64) {
		if n.Mode&TypeMask != Dir {
			links[n.Ino]++
			want := m.files[path]
			if want == nil {
				t.Fatalf("%s should not be a file", path)
			}
			if got := d.read(n, 0, n.Size); !bytes.Equal(got, *want) {
				t.Fatalf("%s has %d bytes that are not the %d expected", path, len(got), len(*want))
			}
			var have uint64
			last := uint64(0)
			n.Extents.All(func(at uint64, e Extent) bool {
				if at%Block != 0 || at < last || at+uint64(e.Len) > n.Size || e.Len == 0 || e.From+e.Len > e.In.Len {
					t.Fatalf("%s has a bad extent at %d: %+v of %+v", path, at, e, e.In)
				}
				last = at + uint64(e.Len)
				have += blocks(e)
				return true
			})
			if have != n.Blocks {
				t.Fatalf("%s says %d blocks and has %d", path, n.Blocks, have)
			}
			return
		}
		if n.Parent != parent {
			t.Fatalf("%s has parent %d, not %d", path, n.Parent, parent)
		}
		subdirs := uint32(0)
		n.Entries.All(func(name string, e Dirent) bool {
			p := path + "/" + name
			seen[p] = true
			if _, ok := m.files[p]; !ok {
				t.Fatalf("%s should not be there", p)
			}
			c, _ := s.Inodes.Get(e.Ino)
			if c == nil || c.Mode&TypeMask != e.Type {
				t.Fatalf("%s leads to no inode of its type", p)
			}
			if e.Type == Dir {
				subdirs++
			}
			walk(p, c, n.Ino)
			return true
		})
		if n.Nlink != 2+subdirs {
			t.Fatalf("%s has %d links and %d subdirectories", path, n.Nlink, subdirs)
		}
	}
	root, _ := s.Inodes.Get(Root)
	walk("", root, Root)
	if len(seen) != len(m.files) {
		t.Fatalf("%d names, not %d", len(seen), len(m.files))
	}
	s.Inodes.All(func(ino uint64, n *Inode) bool {
		if n.Mode&TypeMask == File {
			if n.Nlink != links[ino] {
				t.Fatalf("inode %d says %d links and has %d", ino, n.Nlink, links[ino])
			}
			if n.Nlink == 0 && n.Opens == 0 {
				t.Fatalf("inode %d is kept for nobody", ino)
			}
			bytes_ += n.Blocks * 512
		}
		return true
	})
	if s.Bytes != bytes_ {
		t.Fatalf("the folder says %d bytes and has %d", s.Bytes, bytes_)
	}
}

func TestAgainstAModel(t *testing.T) {
	for seed := range uint64(30) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) { t.Parallel(); random(t, seed, 3000) })
	}
}

func random(t *testing.T, seed uint64, steps int) {
	r := rand.New(rand.NewPCG(seed, 7))
	h := &harness{t: t, d: &disk{}, s: Attach(New(0), "s", "m", nil)}
	m := &model{map[string]*[]byte{}}
	type version struct {
		s *State
		m *model
	}
	var kept []version
	paths := func(dirs bool) []string {
		out := []string{}
		if dirs {
			out = append(out, "")
		}
		for p, v := range m.files {
			if (v == nil) == dirs {
				out = append(out, p)
			}
		}
		slices.Sort(out)
		return out
	}
	pick := func(from []string) string { return from[r.IntN(len(from))] }
	for step := range steps {
		if r.IntN(40) == 0 {
			// Some stay for long, and all together stay small enough to run many of these at the same time.
			if v := (version{h.s, m.clone()}); len(kept) < 12 {
				kept = append(kept, v)
			} else {
				kept[r.IntN(len(kept))] = v
			}
		}
		dirs, files := paths(true), paths(false)
		dir := pick(dirs)
		parent, _ := h.find(dir)
		name := string(rune('a' + r.IntN(8)))
		path := dir + "/" + name
		have, taken := m.files[path]
		expect := func(p *Reply, ok bool) {
			t.Helper()
			if (p.Errno == 0) != ok {
				t.Fatalf("step %d: %s answered %d", step, path, p.Errno)
			}
		}
		op := r.IntN(100)
		switch {
		case op < 12:
			expect(h.do(&Op{Kind: Create, Ino: parent.Ino, Name: name, Mode: 0o644, Flags: NoReplace}), !taken)
			if !taken {
				m.files[path] = &[]byte{}
				n, _ := h.find(path)
				h.do(&Op{Kind: Close, Ino: n.Ino})
			}
		case op < 18:
			if strings.Count(path, "/") > 4 {
				continue
			}
			expect(h.do(&Op{Kind: Mkdir, Ino: parent.Ino, Name: name, Mode: 0o755}), !taken)
			if !taken {
				m.files[path] = nil
			}
		case op < 24:
			expect(h.do(&Op{Kind: Unlink, Ino: parent.Ino, Name: name}), taken && have != nil)
			if taken && have != nil {
				delete(m.files, path)
			}
		case op < 27:
			ok := taken && have == nil && !m.children(path)
			expect(h.do(&Op{Kind: Rmdir, Ino: parent.Ino, Name: name}), ok)
			if ok {
				delete(m.files, path)
			}
		case op < 37 && len(m.files) > 0:
			all := slices.Sorted(maps.Keys(m.files))
			from := pick(all)
			cut := strings.LastIndexByte(from, '/')
			source, _ := h.find(from[:cut])
			moved := m.files[from]
			flags := uint32(r.IntN(3))
			same := taken && have == moved && (have != nil || from == path)
			inside := moved == nil && (path == from || strings.HasPrefix(path, from+"/")) && path != from
			ok := !inside
			switch {
			case flags == NoReplace:
				ok = ok && !taken
			case flags == Exchange:
				ok = ok && taken && !(have == nil && strings.HasPrefix(from, path+"/"))
			case taken && !same:
				ok = ok && (moved == nil) == (have == nil) && !(have == nil && m.children(path))
			}
			expect(h.do(&Op{Kind: Rename, Ino: source.Ino, Name: from[cut+1:], Ino2: parent.Ino, Name2: name, Flags: flags}), ok)
			if !ok || same {
				continue
			}
			move := func(from, to string) map[string]*[]byte {
				out := map[string]*[]byte{}
				for p, v := range m.files {
					if p == from || strings.HasPrefix(p, from+"/") {
						out[to+p[len(from):]] = v
						delete(m.files, p)
					}
				}
				return out
			}
			there := move(from, path)
			if flags == Exchange {
				maps.Copy(m.files, move(path, from))
			} else {
				delete(m.files, path)
			}
			maps.Copy(m.files, there)
		case op < 41 && len(files) > 0:
			n, _ := h.find(pick(files))
			from := ""
			for _, p := range files {
				if q, _ := h.find(p); q.Ino == n.Ino {
					from = p
				}
			}
			expect(h.do(&Op{Kind: Link, Ino: n.Ino, Ino2: parent.Ino, Name: name}), !taken)
			if !taken {
				m.files[path] = m.files[from]
			}
		case len(files) == 0:
		case op < 75:
			f := pick(files)
			n, _ := h.find(f)
			b := m.files[f]
			off := r.IntN(6 * Block)
			data := make([]byte, 1+r.IntN(9*Block))
			switch r.IntN(4) {
			case 0:
				off, data = off&^(Block-1), data[:up(uint64(len(data)))&^(2*Block-1)%uint64(len(data)+1)]
			case 1:
				off, data = len(*b), data[:1+r.IntN(min(len(data), 200))]
			case 2:
				data = data[:1+r.IntN(min(len(data), 200))]
			}
			if len(data) == 0 {
				continue
			}
			for i := range data {
				data[i] = byte(r.Uint32())
			}
			expect(h.do(&Op{Kind: Write, Ino: n.Ino, Off: uint64(off), Data: data}), true)
			if grow := off + len(data) - len(*b); grow > 0 {
				*b = append(*b, make([]byte, grow)...)
			}
			copy((*b)[off:], data)
		case op < 85:
			f := pick(files)
			n, _ := h.find(f)
			b := m.files[f]
			size := r.IntN(len(*b) + 2*Block)
			if r.IntN(3) == 0 {
				size &^= Block - 1
			}
			expect(h.do(&Op{Kind: Setattr, Ino: n.Ino, Valid: SetSize, Len: uint64(size)}), true)
			*b = append(bytes.Clone((*b)[:min(size, len(*b))]), make([]byte, max(0, size-len(*b)))...)
		case op < 90:
			f := pick(files)
			n, _ := h.find(f)
			b := m.files[f]
			off, length := r.IntN(8)*Block, (1+r.IntN(4))*Block
			if r.IntN(2) == 0 {
				off, length = r.IntN(8*Block), 1+r.IntN(4*Block)
			}
			expect(h.do(&Op{Kind: Fallocate, Ino: n.Ino, Off: uint64(off), Len: uint64(length), Flags: PunchHole | KeepSize}), true)
			for i := off; i < min(off+length, len(*b)); i++ {
				(*b)[i] = 0
			}
		default:
			f, g := pick(files), pick(files)
			a, _ := h.find(f)
			b, _ := h.find(g)
			from, to := m.files[f], m.files[g]
			off, off2, length := r.IntN(6)*Block, r.IntN(6)*Block, 1+r.IntN(8*Block)
			p := h.do(&Op{Kind: CopyRange, Ino: a.Ino, Ino2: b.Ino, Off: uint64(off), Off2: uint64(off2), Len: uint64(length)})
			if p.Errno == 18 || p.N == 0 {
				continue
			}
			expect(p, true)
			if want := min(length, len(*from)-off); int(p.N) != want {
				t.Fatalf("copied %d, not %d", p.N, want)
			}
			data := bytes.Clone((*from)[off : off+int(p.N)])
			if grow := off2 + len(data) - len(*to); grow > 0 {
				*to = append(*to, make([]byte, grow)...)
			}
			copy((*to)[off2:], data)
		}
		if step%50 == 0 {
			compare(t, h.d, h.s, m)
		}
	}
	compare(t, h.d, h.s, m)
	for _, v := range kept {
		compare(t, h.d, v.s, v.m)
	}
}

func TestLocks(t *testing.T) {
	h := &harness{t: t, d: &disk{}, s: Attach(Attach(New(0), "s", "m", nil), "o", "n", nil)}
	f := h.do(&Op{Kind: Create, Ino: Root, Name: "f"}).Attr.Ino
	as := func(session string, o Op) int32 {
		h.req++
		o.Ino = f
		var p *Reply
		h.s, p = Apply(h.s, &Change{Session: session, Request: h.req, Op: &o}, Root+h.req)
		return p.Errno
	}
	const again = 11
	for i, step := range []struct {
		session string
		op      Op
		want    int32
	}{
		{"s", Op{Kind: Setlk, Owner: 1, Off: 0, Len: 99, Type: WriteLock}, 0},
		{"o", Op{Kind: Setlk, Owner: 1, Off: 50, Len: 60, Type: ReadLock}, again},
		{"s", Op{Kind: Setlk, Owner: 2, Off: 99, Len: 99, Type: ReadLock}, again},
		{"s", Op{Kind: Setlk, Owner: 1, Off: 40, Len: 69, Type: NoLock}, 0},
		{"o", Op{Kind: Setlk, Owner: 1, Off: 50, Len: 60, Type: ReadLock}, 0},
		{"s", Op{Kind: Setlk, Owner: 2, Off: 50, Len: 60, Type: ReadLock}, 0},
		{"s", Op{Kind: Setlk, Owner: 2, Off: 50, Len: 60, Type: WriteLock}, again},
		{"o", Op{Kind: Setlk, Owner: 7, Type: WriteLock, Flags: Flock}, 0},
		{"s", Op{Kind: Setlk, Owner: 7, Type: ReadLock, Flags: Flock}, again},
		{"o", Op{Kind: Unlock, Owner: 1}, 0},
		{"s", Op{Kind: Setlk, Owner: 2, Off: 50, Len: 60, Type: WriteLock}, 0},
		{"s", Op{Kind: Setlk, Owner: 7, Type: ReadLock, Flags: Flock}, again},
		{"o", Op{Kind: Close}, 0},
		{"s", Op{Kind: Setlk, Owner: 7, Type: ReadLock, Flags: Flock}, 0},
	} {
		if got := as(step.session, step.op); got != step.want {
			t.Fatalf("step %d answered %d, not %d; locks %+v", i, got, step.want, mustInode(h.s, f).Locks)
		}
	}
	// A branch for s alone has the locks of s and nobody else's.
	as("o", Op{Kind: Setlk, Owner: 1, Off: 200, Len: 300, Type: WriteLock})
	alone := Alone(h.s, "s")
	for _, l := range mustInode(alone, f).Locks {
		if l.Session != "s" {
			t.Fatalf("a lock of %q is left", l.Session)
		}
	}
	if len(mustInode(h.s, f).Locks) != len(mustInode(alone, f).Locks)+1 || alone.Sessions.Len() != 1 {
		t.Fatal("the branch lost what it should have kept, or changed what it came from")
	}
}

func TestAnUnlinkedFileStaysWhileItIsOpen(t *testing.T) {
	h := &harness{t: t, d: &disk{}, s: Attach(Attach(New(0), "s", "m", nil), "o", "n", nil)}
	f := h.do(&Op{Kind: Create, Ino: Root, Name: "f"}).Attr.Ino
	h.do(&Op{Kind: Write, Ino: f, Data: []byte("kept")})
	h.s, _ = Apply(h.s, &Change{Session: "o", Request: 1, Op: &Op{Kind: Unlink, Ino: Root, Name: "f"}}, 99)
	n := mustInode(h.s, f)
	if n == nil || string(h.d.read(n, 0, 99)) != "kept" {
		t.Fatal("it is gone")
	}
	if mustInode(Alone(h.s, "o"), f) != nil {
		t.Fatal("it is still there in a branch where nobody has it open")
	}
	h.do(&Op{Kind: Close, Ino: f})
	if mustInode(h.s, f) != nil || h.s.Bytes != 0 {
		t.Fatal("it is still there")
	}
}

func FuzzMessages(f *testing.F) {
	o := Op{Kind: Rename, Ino: 1, Name: "a", Ino2: 300, Name2: "b", Atime: -5}
	f.Add(o.Append(nil))
	p := Reply{Attr: &Attr{Ino: 5, Mtime: -1}, N: 7, Lock: &Lock{Session: "x", End: 9}, Entries: []Entry{{"n", 4, 2}}, Data: []byte("d")}
	f.Add(p.Append(nil))
	f.Fuzz(func(t *testing.T, b []byte) {
		if o, rest, err := ReadOp(b); err == nil {
			again, _, err := ReadOp(o.Append(nil))
			if err != nil || fmt.Sprintf("%+v", again) != fmt.Sprintf("%+v", o) || len(rest) > len(b) {
				t.Fatalf("%+v became %+v", o, again)
			}
		}
		if p, err := ReadReply(b); err == nil {
			if _, err := ReadReply(append(p.Append(nil), p.Data...)); err != nil {
				t.Fatal(err)
			}
		}
	})
}
