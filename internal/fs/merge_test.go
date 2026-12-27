package fs

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// sound checks all that has to agree within one version.
func sound(t testing.TB, s *State) {
	t.Helper()
	links := map[uint64]uint32{}
	var walk func(n *Inode)
	walk = func(n *Inode) {
		if links[n.Ino] != 0 {
			t.Fatalf("directory %d is in two places", n.Ino)
		}
		links[n.Ino] = 2
		n.Entries.All(func(name string, e Dirent) bool {
			c := mustInode(s, e.Ino)
			switch {
			case c == nil:
				t.Fatalf("%q leads nowhere", name)
			case c.Mode&TypeMask != e.Type:
				t.Fatalf("%q has another type than its inode", name)
			case e.Type != Dir:
				links[e.Ino]++
				return true
			case c.Parent != n.Ino:
				t.Fatalf("%q is in %d and says %d", name, n.Ino, c.Parent)
			}
			links[n.Ino]++
			walk(c)
			return true
		})
	}
	walk(mustInode(s, Root))
	bytes, opens := uint64(0), map[uint64]uint32{}
	s.Sessions.All(func(_ SessionID, x *Session) bool {
		x.Opens.All(func(ino uint64, _ uint32) bool { opens[ino]++; return true })
		return true
	})
	s.Inodes.All(func(ino uint64, n *Inode) bool {
		if n.Nlink != links[ino] || n.Opens != opens[ino] || n.Nlink == 0 && n.Opens == 0 {
			t.Fatalf("inode %d has %d links and is open %d times, and says %d and %d", ino, links[ino], opens[ino], n.Nlink, n.Opens)
		}
		b := uint64(0)
		n.Extents.All(func(_ uint64, e Extent) bool { b += blocks(e); return true })
		if b != n.Blocks {
			t.Fatalf("inode %d has %d blocks, and says %d", ino, b, n.Blocks)
		}
		bytes += b * 512
		return true
	})
	if bytes != s.Bytes {
		t.Fatalf("there are %d bytes, and it says %d", bytes, s.Bytes)
	}
}

// tree is what programs see of a version: every path, and what is there.
func tree(d *disk, s *State) map[string]string {
	out := map[string]string{}
	var walk func(path string, n *Inode)
	walk = func(path string, n *Inode) {
		n.Entries.All(func(name string, e Dirent) bool {
			c := mustInode(s, e.Ino)
			out[path+"/"+name] = fmt.Sprintf("%o %d %q %q", c.Mode, c.Nlink, c.Target, d.read(c, 0, c.Size))
			if e.Type == Dir {
				out[path+"/"+name] = fmt.Sprintf("%o", c.Mode)
				walk(path+"/"+name, c)
			}
			return true
		})
	}
	walk("", mustInode(s, Root))
	return out
}

// sides is a folder, and what makes another branch of it with the same disk, as those of a volume have.
func sides(t *testing.T) (*harness, func() *harness) {
	h := &harness{t: t, d: &disk{}, s: Attach(New(0), "s", "m", nil)}
	return h, func() *harness { c := *h; return &c }
}

func (h *harness) must(o *Op) *Attr {
	h.t.Helper()
	p := h.do(o)
	if p.Errno != 0 {
		h.t.Fatalf("operation %+v answered %d", *o, p.Errno)
	}
	return p.Attr
}

func (h *harness) file(dir uint64, name, text string) uint64 {
	h.t.Helper()
	a := h.must(&Op{Kind: Create, Ino: dir, Name: name, Mode: 0o644})
	h.must(&Op{Kind: Write, Ino: a.Ino, Data: []byte(text)})
	h.must(&Op{Kind: Close, Ino: a.Ino})
	return a.Ino
}

func (h *harness) write(ino uint64, text string) {
	h.t.Helper()
	h.must(&Op{Kind: Write, Ino: ino, Data: []byte(text)})
}

func TestMerge(t *testing.T) {
	type both struct{ ours, theirs *harness }
	for _, c := range []struct {
		name      string
		do        func(b both, dir, f, g uint64)
		conflicts []string
		want      string // the tree of paths and data, when it merges without conflicts or with prefer
	}{
		{"nothing", func(both, uint64, uint64, uint64) {}, nil, "/d /d/f=one /g=two"},
		{"different files", func(b both, dir, f, g uint64) { b.ours.write(f, "ONE"); b.theirs.write(g, "TWO") }, nil, "/d /d/f=ONE /g=TWO"},
		{"new files side by side", func(b both, dir, f, g uint64) { b.ours.file(dir, "a", "a"); b.theirs.file(dir, "b", "b") }, nil, "/d /d/a=a /d/b=b /d/f=one /g=two"},
		{"moved here, changed there", func(b both, dir, f, g uint64) {
			b.ours.must2(&Op{Kind: Rename, Ino: dir, Name: "f", Ino2: Root, Name2: "h"})
			b.theirs.write(f, "ONE")
		}, nil, "/d /g=two /h=ONE"},
		{"changed here, moved there", func(b both, dir, f, g uint64) {
			b.ours.write(f, "ONE")
			b.theirs.must2(&Op{Kind: Rename, Ino: dir, Name: "f", Ino2: Root, Name2: "h"})
		}, nil, "/d /g=two /h=ONE"},
		{"replaced there", func(b both, dir, f, g uint64) {
			b.theirs.file(Root, "new", "three")
			b.theirs.must2(&Op{Kind: Rename, Ino: Root, Name: "new", Ino2: Root, Name2: "g"})
		}, nil, "/d /d/f=one /g=three"},
		{"the same file", func(b both, dir, f, g uint64) { b.ours.write(f, "ONE"); b.theirs.write(f, "Uno") }, []string{"/d/f"}, "/d /d/f=Uno /g=two"},
		{"the same name", func(b both, dir, f, g uint64) { b.ours.file(dir, "a", "ours"); b.theirs.file(dir, "a", "theirs") }, []string{"/d/a"}, "/d /d/a=theirs /d/f=one /g=two"},
		{"removed on both sides", func(b both, dir, f, g uint64) {
			for _, h := range []*harness{b.ours, b.theirs} {
				h.must2(&Op{Kind: Unlink, Ino: Root, Name: "g"})
			}
		}, nil, "/d /d/f=one"},
		{"removed here, changed there", func(b both, dir, f, g uint64) {
			b.ours.must2(&Op{Kind: Unlink, Ino: Root, Name: "g"})
			b.theirs.write(g, "TWO")
		}, []string{"/g"}, "/d /d/f=one"},
		{"changed here, removed there", func(b both, dir, f, g uint64) {
			b.ours.write(g, "TWO")
			b.theirs.must2(&Op{Kind: Unlink, Ino: Root, Name: "g"})
		}, []string{"/g"}, "/d /d/f=one"},
		{"a file added to a directory that is gone", func(b both, dir, f, g uint64) {
			b.ours.must2(&Op{Kind: Unlink, Ino: dir, Name: "f"})
			b.ours.must2(&Op{Kind: Rmdir, Ino: Root, Name: "d"})
			b.theirs.file(dir, "a", "a")
		}, []string{"/d"}, "/g=two"},
		{"a directory removed there that got a file here", func(b both, dir, f, g uint64) {
			b.theirs.must2(&Op{Kind: Unlink, Ino: dir, Name: "f"})
			b.theirs.must2(&Op{Kind: Rmdir, Ino: Root, Name: "d"})
			b.ours.file(dir, "a", "a")
		}, []string{"/d/a"}, "/g=two"},
		{"a new tree", func(b both, dir, f, g uint64) {
			x := b.theirs.must(&Op{Kind: Mkdir, Ino: Root, Name: "x", Mode: 0o755})
			y := b.theirs.must(&Op{Kind: Mkdir, Ino: x.Ino, Name: "y", Mode: 0o755})
			b.theirs.file(y.Ino, "z", "z")
			b.theirs.must(&Op{Kind: Link, Ino: g, Ino2: y.Ino, Name: "g2"})
			b.ours.write(g, "TWO")
		}, nil, "/d /d/f=one /g=TWO /x /x/y /x/y/g2=TWO /x/y/z=z"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h, fork := sides(t)
			dir := h.must(&Op{Kind: Mkdir, Ino: Root, Name: "d", Mode: 0o755}).Ino
			f, g := h.file(dir, "f", "one"), h.file(Root, "g", "two")
			b := both{fork(), fork()}
			b.theirs.ver += 1000 // the DataVers of a volume, and so its inodes' numbers, are never given twice
			c.do(b, dir, f, g)
			for _, prefer := range []bool{false, true} {
				s, conflicts := Merge(h.s, b.ours.s, b.theirs.s, prefer, 5, 1<<40)
				if (len(conflicts) > 0) != (len(c.conflicts) > 0) || (s == nil) != (len(conflicts) > 0 && !prefer) {
					t.Fatalf("conflicts %v", conflicts)
				}
				for _, path := range c.conflicts {
					if !slices.ContainsFunc(conflicts, func(x Conflict) bool { return x.Path == path }) {
						t.Errorf("no conflict at %s in %v", path, conflicts)
					}
				}
				if s == nil {
					continue
				}
				sound(t, s)
				if s.Version != b.ours.s.Version+1 {
					t.Errorf("version %d after %d", s.Version, b.ours.s.Version)
				}
				if got := short(h.d, s); got != c.want {
					t.Errorf("merged to %s, not %s", got, c.want)
				}
			}
		})
	}
}

func (h *harness) must2(o *Op) {
	h.t.Helper()
	if p := h.do(o); p.Errno != 0 {
		h.t.Fatalf("operation %+v answered %d", *o, p.Errno)
	}
}

func short(d *disk, s *State) string {
	var out []string
	for path, what := range tree(d, s) {
		if what[0] == '4' {
			out = append(out, path)
		} else {
			_, data, _ := strings.Cut(what, `"" "`)
			out = append(out, path+"="+strings.TrimSuffix(data, `"`))
		}
	}
	slices.Sort(out)
	return strings.Join(out, " ")
}

// TestMergeAtRandom lets two sides change different directories, and expects each merge to have both sides as they
// are. With odd seeds they change the same as well, and something sound has to come of it.
func TestMergeAtRandom(t *testing.T) {
	for seed := range uint64(20) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			r := rand.New(rand.NewPCG(seed, 11))
			shared := seed%2 == 1
			ours, fork := sides(t)
			dirs := []uint64{ours.must(&Op{Kind: Mkdir, Ino: Root, Name: "ours", Mode: 0o755}).Ino,
				ours.must(&Op{Kind: Mkdir, Ino: Root, Name: "theirs", Mode: 0o755}).Ino}
			theirs := fork()
			mess := func(h *harness, top uint64) {
				at := top
				names := func(ino uint64) (string, Dirent) {
					n := mustInode(h.s, ino)
					var all []string
					n.Entries.All(func(name string, _ Dirent) bool { all = append(all, name); return true })
					if len(all) == 0 {
						return "", Dirent{}
					}
					name := all[r.IntN(len(all))]
					e, _ := n.Entries.Get(name)
					return name, e
				}
				for _, e := names(at); e.Type == Dir && r.IntN(3) > 0; _, e = names(at) {
					at = e.Ino
				}
				name, e := names(at)
				to := string(rune('a' + r.IntN(6)))
				switch r.IntN(8) {
				case 0:
					h.do(&Op{Kind: Mkdir, Ino: at, Name: to, Mode: 0o755})
				case 1:
					h.do(&Op{Kind: Unlink, Ino: at, Name: name})
					h.do(&Op{Kind: Rmdir, Ino: at, Name: name})
				case 2:
					h.do(&Op{Kind: Rename, Ino: at, Name: name, Ino2: top, Name2: to})
				case 3:
					if e.Type == File {
						h.do(&Op{Kind: Link, Ino: e.Ino, Ino2: at, Name: to})
					}
				case 4:
					h.do(&Op{Kind: Setattr, Ino: e.Ino, Valid: SetMode, Mode: uint32(r.IntN(8))})
				default:
					if a := h.do(&Op{Kind: Create, Ino: at, Name: to, Mode: 0o644}).Attr; a != nil {
						h.do(&Op{Kind: Write, Ino: a.Ino, Off: r.Uint64N(9000), Data: []byte(fmt.Sprint(r.Uint64()))})
						h.do(&Op{Kind: Close, Ino: a.Ino})
					}
				}
			}
			base := theirs.s
			for round := range uint64(6) {
				theirs.ver += 1 << 20
				theirs.req, ours.req = max(theirs.req, ours.req), max(theirs.req, ours.req)
				for range 40 {
					mess(theirs, dirs[1])
					if shared {
						mess(ours, dirs[r.IntN(2)])
					} else {
						mess(ours, dirs[0])
					}
				}
				sound(t, ours.s)
				sound(t, theirs.s)
				merged, conflicts := Merge(base, ours.s, theirs.s, shared, 5, 1<<40+round)
				if !shared && len(conflicts) > 0 {
					t.Fatalf("round %d: %v", round, conflicts)
				}
				sound(t, merged)
				if !shared {
					want := paths(merged, "/ours")
					if have := paths(ours.s, "/ours"); have != want {
						t.Fatalf("round %d: ours was\n%s\nand is\n%s", round, have, want)
					}
					if have, want := paths(theirs.s, "/theirs"), paths(merged, "/theirs"); have != want {
						t.Fatalf("round %d: theirs has\n%s\nand it became\n%s", round, have, want)
					}
				}
				if d := Diff(ours.s, merged); !shared {
					for _, x := range d {
						if !strings.HasPrefix(x.Path, "/theirs") {
							t.Fatalf("round %d: the merge changed %v", round, x)
						}
					}
				}
				ours.s, base = merged, theirs.s
			}
		})
	}
}

// paths is every path below one, with the inode's attributes and where its data is.
func paths(s *State, top string) string {
	var out strings.Builder
	var walk func(path string, n *Inode)
	walk = func(path string, n *Inode) {
		if strings.HasPrefix(path, top) {
			fmt.Fprintf(&out, "%s %d %o %d %d", path, n.Ino, n.Mode, n.Nlink, n.Size)
			n.Extents.All(func(at uint64, e Extent) bool { fmt.Fprintf(&out, " %d:%p+%d", at, e.In, e.Len); return true })
			out.WriteByte('\n')
		}
		n.Entries.All(func(name string, e Dirent) bool { walk(path+"/"+name, mustInode(s, e.Ino)); return true })
	}
	walk("", mustInode(s, Root))
	return out.String()
}

func TestDiff(t *testing.T) {
	h, _ := sides(t)
	d := h.must(&Op{Kind: Mkdir, Ino: Root, Name: "d", Mode: 0o755}).Ino
	e := h.must(&Op{Kind: Mkdir, Ino: d, Name: "e", Mode: 0o755}).Ino
	f, g := h.file(e, "f", "one"), h.file(Root, "g", "two")
	h.file(e, "same", "same")
	was := h.s
	h.write(f, "ONE")
	h.must(&Op{Kind: Setattr, Ino: g, Valid: SetMode, Mode: 0o600})
	h.must2(&Op{Kind: Rename, Ino: d, Name: "e", Ino2: Root, Name2: "E"})
	h.must2(&Op{Kind: Rmdir, Ino: Root, Name: "d"})
	h.file(e, "new", "new")
	got := Diff(was, h.s)
	want := []Difference{{Path: "/E", How: "moved", From: "/d/e", Dir: true}, {Path: "/E/f", How: "changed"}, {Path: "/E/f", How: "moved", From: "/d/e/f"},
		{Path: "/E/new", How: "added"}, {Path: "/d", How: "removed", Dir: true}, {Path: "/g", How: "attributes"}}
	// What only came along with its directory is not named, unless it was changed as well.
	if !slices.Equal(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
	if d := Diff(h.s, h.s); len(d) != 0 {
		t.Errorf("a version differs from itself: %v", d)
	}
}
