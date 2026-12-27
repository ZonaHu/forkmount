package store

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"forkmount/internal/fs"
)

// dump is all that a version says, data included, as one string.
func dump(t testing.TB, v *Volume, s *fs.State) string {
	t.Helper()
	var b bytes.Buffer
	fmt.Fprintf(&b, "version %d bytes %d\n", s.Version, s.Bytes)
	s.Inodes.All(func(ino uint64, n *fs.Inode) bool {
		data := make([]byte, n.Size)
		if n.Mode&fs.TypeMask == fs.File {
			if err := v.Read(n, 0, data); err != nil {
				t.Fatal(err)
			}
		}
		fmt.Fprintf(&b, "%d %+v parent %d target %q locks %+v opens %d data %x\n", ino, n.Attr, n.Parent, n.Target, n.Locks, n.Opens, sha256.Sum256(data))
		n.Entries.All(func(k string, e fs.Dirent) bool { fmt.Fprintf(&b, "  %q %v\n", k, e); return true })
		n.Xattrs.All(func(k, x string) bool { fmt.Fprintf(&b, "  %q=%q\n", k, x); return true })
		return true
	})
	s.Sessions.All(func(id string, n *fs.Session) bool {
		fmt.Fprintf(&b, "session %x of %q\n", id, n.Machine)
		n.Replies.All(func(k uint64, p *fs.Reply) bool { fmt.Fprintf(&b, "  %d: %x\n", k, p.Append(nil)); return true })
		n.Opens.All(func(k uint64, _ uint32) bool { fmt.Fprintf(&b, "  open %d\n", k); return true })
		n.Locked.All(func(k uint64, _ uint32) bool { fmt.Fprintf(&b, "  locked %d\n", k); return true })
		return true
	})
	return b.String()
}

type load struct {
	t     testing.TB
	r     *rand.Rand
	v     *Volume
	at    []Place
	reqs  map[Place]uint64
	files int
	big   int
	// changed is called after each change.
	changed func()
}

func newLoad(t testing.TB, v *Volume, seed uint64) *load {
	l := &load{t: t, r: rand.New(rand.NewPCG(seed, 3)), v: v, reqs: map[Place]uint64{}, files: 6, big: 40000, changed: func() {}}
	for i := range 2 {
		w, err := v.Attach(Hello{Session: fmt.Sprintf("session-%d-%08d", i, seed)[:16], Machine: fmt.Sprint("m", i)})
		if err != nil {
			t.Fatal(err)
		}
		l.at = append(l.at, w.Place)
	}
	return l
}

func (l *load) do(p Place, o *fs.Op) *fs.Reply {
	b := l.v.Branch(p.Branch)
	l.reqs[p]++
	r, _, err := l.v.Change(b, &fs.Change{Session: p.Session, Request: l.reqs[p], Done: l.reqs[p] - 1, Op: o})
	if err != nil {
		l.t.Fatal(err)
	}
	l.changed()
	return r
}

// step does one random thing to a random branch.
func (l *load) step() {
	r := l.r
	p := l.at[r.IntN(len(l.at))]
	b := l.v.Branch(p.Branch)
	name := fmt.Sprint("f", r.IntN(l.files))
	root, _ := b.Head().Inodes.Get(fs.Root)
	have, ok := root.Entries.Get(name)
	switch op := r.IntN(20); {
	case !ok:
		made := l.do(p, &fs.Op{Kind: fs.Create, Ino: fs.Root, Name: name, Mode: 0o644})
		l.do(p, &fs.Op{Kind: fs.Close, Ino: made.Attr.Ino})
	case op == 0:
		l.do(p, &fs.Op{Kind: fs.Unlink, Ino: fs.Root, Name: name})
	case op == 1:
		l.do(p, &fs.Op{Kind: fs.Rename, Ino: fs.Root, Name: name, Ino2: fs.Root, Name2: fmt.Sprint("f", r.IntN(l.files))})
	case op == 2:
		l.do(p, &fs.Op{Kind: fs.Setattr, Ino: have.Ino, Valid: fs.SetSize, Len: r.Uint64N(uint64(l.big))})
	case op == 3:
		l.do(p, &fs.Op{Kind: fs.Setxattr, Ino: have.Ino, Name: "user.x", Name2: fmt.Sprint(r.IntN(100))})
	case op == 4:
		l.do(p, &fs.Op{Kind: fs.Setlk, Ino: have.Ino, Owner: 1, Off: r.Uint64N(50), Len: 50 + r.Uint64N(50), Type: uint32(r.IntN(3))})
	case op == 5:
		other, ok := root.Entries.Get(fmt.Sprint("f", r.IntN(l.files)))
		if ok {
			l.do(p, &fs.Op{Kind: fs.CopyRange, Ino: have.Ino, Ino2: other.Ino, Len: 1 << 30})
		}
	default:
		data := make([]byte, 1+r.IntN(l.big))
		if r.IntN(2) == 0 {
			data = data[:1+r.IntN(min(100, len(data)))]
		}
		for i := range data {
			data[i] = byte(r.Uint32())
		}
		l.do(p, &fs.Op{Kind: fs.Write, Ino: have.Ino, Off: r.Uint64N(uint64(l.big)), Data: data})
	}
}

func open(t testing.TB, o Options) *Volume {
	t.Helper()
	v, err := Open(o)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func all(t testing.TB, v *Volume) map[string]string {
	out := map[string]string{}
	for _, b := range v.Branches() {
		out[fmt.Sprint("branch ", b.ID, b.Name, b.Of, b.Machine)] = dump(t, v, b.Head())
		out[fmt.Sprint("base ", b.ID)] = dump(t, v, b.Base)
		out[fmt.Sprint("merged ", b.ID)] = dump(t, v, b.Merged)
	}
	for _, h := range v.Holds() {
		for k, s := range h.states {
			out[fmt.Sprint("hold ", h.ID, h.Open, h.Machine, k)] = dump(t, v, s)
		}
	}
	for k, p := range v.starts {
		out[fmt.Sprintf("start %x", fmt.Sprint(k))] = fmt.Sprint(p)
	}
	out["ids"] = fmt.Sprint(v.lastID, v.lastData)
	return out
}

func same(t *testing.T, what string, was, is map[string]string) {
	t.Helper()
	for k := range was {
		if was[k] != is[k] {
			t.Fatalf("%s: %s was\n%s\nand is\n%s", what, k, was[k], is[k])
		}
	}
	if len(was) != len(is) {
		t.Fatalf("%s: %d things, not %d", what, len(is), len(was))
	}
}

// TestAllComesBack ends the server at random moments, with and without a word, and looks at every version after.
func TestAllComesBack(t *testing.T) {
	for seed := range seeds(8) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			o := Options{Dir: t.TempDir(), Recent: 8, Limit: 24 << 20}
			v := open(t, o)
			l := newLoad(t, v, seed)
			r := l.r
			var held []*Hold
			for round := range 12 {
				for range 60 {
					l.step()
					switch p := l.at[r.IntN(len(l.at))]; r.IntN(60) {
					case 0:
						h, err := v.Hold(p, v.Branch(p.Branch).Head().Version)
						if err != nil {
							t.Fatal(err)
						}
						held = append(held, h)
					case 1:
						if len(held) > 0 {
							h := held[r.IntN(len(held))]
							for _, version := range h.Versions() {
								if r.IntN(3) == 0 {
									v.Saw(h, version, version)
								}
							}
							if err := v.Keep(h); err != nil {
								t.Fatal(err)
							}
						}
					case 2:
						if len(l.at) < 6 {
							w, err := v.Attach(Hello{Session: p.Session, Branch: p.Branch, Seen: v.Branch(p.Branch).Head().Version,
								Epoch: uint64(len(v.epochs)), Machine: fmt.Sprint("fork-", round, r.IntN(1000))})
							if err != nil || !w.Forked {
								t.Fatal(err, w)
							}
							l.at = append(l.at, w.Place)
							l.reqs[w.Place] = l.reqs[p]
						}
					case 3:
						if err := v.Checkpoint(); err != nil {
							t.Fatal(err)
						}
					case 4:
						if err := v.Sync(); err != nil {
							t.Fatal(err)
						}
					case 5:
						if b := v.Branch(p.Branch); b.Of != 0 {
							if m, err := v.Merge(b, v.Branch(b.Of), r.IntN(2) == 0); err != nil || m.Done && b.Merged != b.Head() {
								t.Fatal(err, m)
							}
						}
					}
				}
				was := all(t, v)
				if r.IntN(2) == 0 {
					if err := v.Close(); err != nil {
						t.Fatal(err)
					}
				} else { // it is killed: nothing is written, and the system closes the files
					v.log.Close()
					v.data.Close()
					v.lock.Close()
				}
				v = open(t, o)
				l.v = v
				same(t, fmt.Sprint("round ", round), was, all(t, v))
				held = v.Holds()
			}
		})
	}
}

// TestTheHostCrashes keeps of the files what a disk would have: all that was synced, any part of what was not.
func TestTheHostCrashes(t *testing.T) {
	for seed := range seeds(12) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			// So little room that space is used again all the time.
			o := Options{Dir: dir, Recent: 6, Limit: 3 << 20, Boot: "0"}
			v := open(t, o)
			l := newLoad(t, v, seed)
			l.files, l.big = 4, 60000
			r := l.r
			for crash := range 6 {
				states := map[string]string{}
				note := func() {
					for _, b := range v.Branches() {
						states[fmt.Sprint(b.ID, " ", b.Head().Version)] = dump(t, v, b.Head())
					}
				}
				note()
				l.changed = note
				var disk map[string][]byte
				var least map[uint64]uint64
				v.onDisk = func() {
					disk = files(t, dir)
					least = map[uint64]uint64{}
					for _, b := range v.Branches() {
						least[b.ID] = b.Head().Version
					}
				}
				synced := func() {
					if err := v.Sync(); err != nil {
						t.Fatal(err)
					}
				}
				v.sync(true)
				for range 100 + r.IntN(300) {
					l.step()
					switch r.IntN(30) {
					case 0:
						synced()
					case 1:
						if err := v.Idle(); err != nil {
							t.Fatal(err)
						}
						synced()
					case 2:
						if r.IntN(4) == 0 {
							if err := v.Checkpoint(); err != nil {
								t.Fatal(err)
							}
							synced()
						}
					}
				}
				if len(l.at) < 4 {
					p := l.at[0]
					w, err := v.Attach(Hello{Session: p.Session, Branch: p.Branch, Seen: v.Branch(p.Branch).Head().Version, Epoch: uint64(len(v.epochs)), Machine: fmt.Sprint("fork", crash)})
					if err != nil {
						t.Fatal(err)
					}
					synced()
					l.at = append(l.at, w.Place)
					l.reqs[w.Place] = l.reqs[p]
					note()
				}
				for range r.IntN(60) {
					l.step()
				}
				old, seen := v, v.Branch(Main).Head().Version
				now := files(t, dir)
				old.log.Close()
				old.data.Close()
				old.lock.Close()
				for name, b := range now {
					was := disk[name]
					out := bytes.Clone(b)
					for at := 0; at < len(b); at += 512 {
						end := min(at+512, len(b))
						if name == "lock" || r.IntN(4) > 0 {
							continue
						}
						n := 0
						if at < len(was) {
							n = copy(out[at:end], was[at:min(end, len(was))])
						}
						clear(out[at+n : end])
					}
					if name != "data" && r.IntN(2) == 0 && len(out) > len(was) {
						out = out[:len(was)+r.IntN(len(out)-len(was)+1)]
					}
					if err := os.WriteFile(filepath.Join(dir, name), out, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				o.Boot = fmt.Sprint(crash + 1)
				v = open(t, o)
				l.v = v
				for _, b := range v.Branches() {
					version := b.Head().Version
					if version < least[b.ID] {
						t.Fatalf("crash %d: branch %d is back at version %d, and %d was synced", crash, b.ID, version, least[b.ID])
					}
					if was := states[fmt.Sprint(b.ID, " ", version)]; was != dump(t, v, b.Head()) {
						t.Fatalf("crash %d: version %d of branch %d was\n%s\nand is\n%s", crash, version, b.ID, was, dump(t, v, b.Head()))
					}
					for _, s := range b.recent {
						if was, ok := states[fmt.Sprint(b.ID, " ", s.Version)]; ok && was != dump(t, v, s) {
							t.Fatalf("crash %d: the older version %d is not what it was", crash, s.Version)
						}
					}
				}
				p := l.at[0]
				_, err := v.Attach(Hello{Session: p.Session, Branch: Main, Seen: seen, Epoch: uint64(crash), Machine: "m0"})
				if lost := v.epochs[crash][Main] < seen; lost != errors.Is(err, ErrLost) {
					t.Fatalf("crash %d: versions lost: %v, and the machine was told %v", crash, lost, err)
				}
				for p := range l.reqs {
					l.reqs[p] += 1000
				}
			}
		})
	}
}

func files(t testing.TB, dir string) map[string][]byte {
	out := map[string][]byte{}
	names, _ := filepath.Glob(dir + "/*")
	for _, n := range names {
		b, err := os.ReadFile(n)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(n)] = b
	}
	return out
}

func TestSpaceComesBack(t *testing.T) {
	v := open(t, Options{Dir: t.TempDir(), Recent: 4, Limit: 4 << 20})
	l := newLoad(t, v, 1)
	p := l.at[0]
	f := l.do(p, &fs.Op{Kind: fs.Create, Ino: fs.Root, Name: "f"}).Attr.Ino
	for i := range 200 { // 200 times a quarter of all there is
		data := bytes.Repeat([]byte{byte(i)}, 1<<20)
		if r := l.do(p, &fs.Op{Kind: fs.Write, Ino: f, Data: data}); r.Errno != 0 {
			used, _ := v.Used()
			t.Fatalf("write %d failed with %d, and %d bytes are used", i, r.Errno, used)
		}
	}
	for i := range 5 {
		r := l.do(p, &fs.Op{Kind: fs.Write, Ino: f, Off: uint64(i) << 20, Data: make([]byte, 1<<20)})
		if i < 3 && r.Errno != 0 || i == 4 && r.Errno != 28 {
			t.Fatalf("megabyte %d answered %d", i, r.Errno)
		}
	}
}

// seeds are the first n numbers, or as many others from FORKMOUNT_SEED on.
func seeds(n uint64) func(func(uint64) bool) {
	from, _ := strconv.ParseUint(os.Getenv("FORKMOUNT_SEED"), 10, 64)
	return func(yield func(uint64) bool) {
		for i := from; i < from+n && yield(i); i++ {
		}
	}
}
