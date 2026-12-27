package fuse

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"forkmount/internal/client"
	"forkmount/internal/server"
)

// cluster is a server on a loopback address, and machines with loopback addresses of their own.
type cluster struct {
	t        testing.TB
	s        *server.Server
	at       string
	mu       sync.Mutex
	machines map[string]*server.Machine
	next     int
}

func (c *cluster) WhoIs(_ context.Context, address string) (*server.Machine, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.machines[address], nil
}

func newCluster(t testing.TB) *cluster {
	log.SetOutput(io.Discard)
	if os.Getenv("FORKMOUNT_LOG") != "" {
		log.SetOutput(os.Stderr)
	}
	c := &cluster{t: t, machines: map[string]*server.Machine{}}
	var err error
	c.s, err = server.New(server.Config{Dir: t.TempDir(), Volumes: map[string]server.VolumeConfig{"v": {LimitMiB: 1024}}}, c, "boot")
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c.at = l.Addr().String()
	go c.s.Serve(l)
	t.Cleanup(func() { l.Close(); c.s.Close() })
	return c
}

// box is a machine with its mount.
type box struct {
	dir, address string
	c            *client.Client
	cluster      *cluster
}

func (c *cluster) box() *box {
	c.t.Helper()
	if os.Getuid() != 0 {
		c.t.Skip("only root can mount")
	}
	c.mu.Lock()
	c.next++
	b := &box{dir: filepath.Join(c.t.TempDir(), "mnt"), address: fmt.Sprintf("127.0.1.%d", c.next), cluster: c}
	c.mu.Unlock()
	b.become()
	b.c = client.New(func(ctx context.Context) (net.Conn, error) {
		d := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.ParseIP(b.address)}}
		return d.DialContext(ctx, "tcp", c.at)
	})
	ctx, stop := context.WithCancel(context.Background())
	go b.c.Run(ctx)
	if err := b.c.Ready(ctx); err != nil {
		c.t.Fatal(err)
	}
	ready, over := make(chan struct{}), make(chan error, 1)
	go func() { over <- Serve(b.c, b.dir, func() { close(ready) }) }()
	select {
	case <-ready:
	case err := <-over:
		c.t.Fatal(err)
	case <-time.After(5 * time.Second):
		c.t.Fatal("no mount after 5 seconds")
	}
	c.t.Cleanup(func() {
		if err := Unmount(b.dir); err != nil {
			c.t.Error(err)
		}
		select {
		case err := <-over:
			if err != nil {
				c.t.Error(err)
			}
		case <-time.After(5 * time.Second):
			c.t.Error("the mount is still there 5 seconds after it was unmounted")
		}
		stop()
	})
	return b
}

// become makes another machine of the box, as if this one had been started from the point of the one it was.
func (b *box) become() { b.join("") }

// join is become, with a label that says which branch the machine is to have.
func (b *box) join(branch string) {
	b.cluster.mu.Lock()
	b.cluster.next++
	b.cluster.machines[b.address] = &server.Machine{ID: fmt.Sprint("m", b.cluster.next), Labels: map[string]string{}, Services: map[string]string{"forkmount": `{"volume":"v"}`}}
	if branch != "" {
		b.cluster.machines[b.address].Labels[server.Label] = branch
	}
	b.cluster.mu.Unlock()
}

func (b *box) path(name string) string { return filepath.Join(b.dir, name) }

func ok(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func is(t testing.TB, err error, want syscall.Errno) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%v, not %v", err, want)
	}
}

func text(t testing.TB, path, want string) {
	t.Helper()
	b, err := os.ReadFile(path)
	ok(t, err)
	if string(b) != want {
		t.Fatalf("%s has %.60q, not %.60q", path, b, want)
	}
}

func names(t testing.TB, dir string) string {
	t.Helper()
	d, err := os.ReadDir(dir)
	ok(t, err)
	var out []string
	for _, e := range d {
		out = append(out, e.Name())
	}
	return strings.Join(out, " ")
}

func TestFiles(t *testing.T) {
	c := newCluster(t)
	a, b := c.box(), c.box()
	t.Run("one writes and the other reads", func(t *testing.T) {
		for i := range 50 {
			want := strings.Repeat(fmt.Sprint(i, " "), 1+i*97)
			ok(t, os.WriteFile(a.path("f"), []byte(want), 0o644))
			text(t, b.path("f"), want)
			ok(t, os.WriteFile(b.path("f"), []byte("b"+want), 0o644))
			text(t, a.path("f"), "b"+want)
		}
	})
	t.Run("the mtime says nothing", func(t *testing.T) {
		then := time.Unix(1000, 5)
		ok(t, os.WriteFile(a.path("same"), []byte("one"), 0o644))
		ok(t, os.Chtimes(a.path("same"), then, then))
		r, err := os.Open(b.path("same"))
		ok(t, err)
		defer r.Close()
		for i := range 50 {
			want := fmt.Sprintf("%03d", i)
			w, err := os.OpenFile(a.path("same"), os.O_WRONLY, 0)
			ok(t, err)
			w.WriteString(want)
			ok(t, w.Close())
			ok(t, os.Chtimes(a.path("same"), then, then))
			got := make([]byte, 3)
			_, err = r.ReadAt(got, 0)
			ok(t, err)
			if string(got) != want {
				t.Fatalf("%s, not %s", got, want)
			}
			if info, _ := r.Stat(); !info.ModTime().Equal(then) {
				t.Fatal(info.ModTime())
			}
		}
	})
	t.Run("names", func(t *testing.T) {
		ok(t, os.Mkdir(a.path("d"), 0o755))
		ok(t, os.WriteFile(a.path("d/one"), []byte("1"), 0o600))
		ok(t, os.Rename(b.path("d/one"), b.path("d/two")))
		_, err := os.Stat(a.path("d/one"))
		is(t, err, syscall.ENOENT)
		ok(t, os.Link(a.path("d/two"), a.path("d/three")))
		ok(t, os.Symlink("two", b.path("d/link")))
		text(t, a.path("d/link"), "1")
		if got := names(t, a.path("d")); got != "link three two" {
			t.Fatal(got)
		}
		is(t, os.Remove(a.path("d")), syscall.ENOTEMPTY)
		is(t, os.Mkdir(b.path("d"), 0o755), syscall.EEXIST)
		var s syscall.Stat_t
		ok(t, syscall.Stat(b.path("d/three"), &s))
		if s.Nlink != 2 || s.Mode != syscall.S_IFREG|0o600 {
			t.Fatalf("%+v", s)
		}
		_, err = os.OpenFile(b.path("d/two"), os.O_CREATE|os.O_EXCL, 0o644)
		is(t, err, syscall.EEXIST)
		ok(t, os.RemoveAll(b.path("d")))
		_, err = os.ReadDir(a.path("d"))
		is(t, err, syscall.ENOENT)
	})
	t.Run("replaced under a reader", func(t *testing.T) {
		ok(t, os.WriteFile(a.path("r"), []byte("old"), 0o644))
		r, err := os.Open(b.path("r"))
		ok(t, err)
		defer r.Close()
		ok(t, os.WriteFile(a.path("r.new"), []byte("new!"), 0o644))
		ok(t, os.Rename(a.path("r.new"), a.path("r")))
		text(t, b.path("r"), "new!")
		got, err := io.ReadAll(r) // what it has open is still there
		ok(t, err)
		if string(got) != "old" {
			t.Fatalf("%q", got)
		}
	})
	t.Run("a big directory", func(t *testing.T) {
		ok(t, os.Mkdir(a.path("big"), 0o755))
		var want []string
		for i := range 3000 {
			name := fmt.Sprintf("a-file-with-a-rather-long-name-%05d", i)
			want = append(want, name)
			ok(t, syscall.Mknod(a.path("big/"+name), syscall.S_IFREG|0o644, 0))
		}
		if got := names(t, b.path("big")); got != strings.Join(want, " ") {
			t.Fatal("the listing is not what was made")
		}
	})
	t.Run("holes and sizes", func(t *testing.T) {
		f, err := os.Create(a.path("sparse"))
		ok(t, err)
		defer f.Close()
		_, err = f.WriteAt([]byte("end"), 1<<30)
		ok(t, err)
		var s syscall.Stat_t
		ok(t, syscall.Stat(b.path("sparse"), &s))
		if s.Size != 1<<30+3 || s.Blocks != 8 {
			t.Fatalf("size %d, blocks %d", s.Size, s.Blocks)
		}
		at, err := f.Seek(5, 3) // SEEK_DATA
		ok(t, err)
		if at != 1<<30 {
			t.Fatal(at)
		}
		ok(t, f.Truncate(1<<20))
		ok(t, syscall.Fallocate(int(f.Fd()), 0, 0, 2<<20))
		ok(t, syscall.Stat(b.path("sparse"), &s))
		if s.Size != 2<<20 {
			t.Fatal(s.Size)
		}
		ok(t, os.WriteFile(a.path("hole"), bytes.Repeat([]byte("x"), 5*4096), 0o644))
		h, err := os.OpenFile(a.path("hole"), os.O_RDWR, 0)
		ok(t, err)
		defer h.Close()
		ok(t, syscall.Fallocate(int(h.Fd()), 3, 4096+100, 2*4096)) // PUNCH_HOLE | KEEP_SIZE
		want := bytes.Repeat([]byte("x"), 5*4096)
		clear(want[4196 : 4196+8192])
		text(t, b.path("hole"), string(want))
	})
	t.Run("a file without a name", func(t *testing.T) {
		f, err := os.Create(a.path("gone"))
		ok(t, err)
		ok(t, os.Remove(b.path("gone")))
		_, err = f.WriteString("still here")
		ok(t, err)
		got := make([]byte, 10)
		_, err = f.ReadAt(got, 0)
		ok(t, err)
		if string(got) != "still here" {
			t.Fatalf("%q", got)
		}
		ok(t, f.Close())
	})
	t.Run("attributes", func(t *testing.T) {
		ok(t, os.WriteFile(a.path("x"), nil, 0o644))
		ok(t, syscall.Setxattr(a.path("x"), "user.a", []byte("value"), 0))
		got := make([]byte, 100)
		n, err := syscall.Getxattr(b.path("x"), "user.a", got)
		ok(t, err)
		if string(got[:n]) != "value" {
			t.Fatalf("%q", got[:n])
		}
		n, err = syscall.Listxattr(b.path("x"), got)
		ok(t, err)
		if string(got[:n]) != "user.a\x00" {
			t.Fatalf("%q", got[:n])
		}
		ok(t, syscall.Removexattr(b.path("x"), "user.a"))
		_, err = syscall.Getxattr(a.path("x"), "user.a", got)
		is(t, err, syscall.ENODATA)
		ok(t, os.Chown(b.path("x"), 12, 34))
		ok(t, syscall.Chmod(b.path("x"), 0o4755))
		var s syscall.Stat_t
		ok(t, syscall.Stat(a.path("x"), &s))
		if s.Uid != 12 || s.Gid != 34 || s.Mode&0o7777 != 0o4755 {
			t.Fatalf("%+v", s)
		}
		var fs syscall.Statfs_t
		ok(t, syscall.Statfs(a.dir, &fs))
		if fs.Blocks*uint64(fs.Bsize) != 1<<30 || fs.Bfree >= fs.Blocks {
			t.Fatalf("%+v", fs)
		}
	})
	t.Run("mapped into memory", func(t *testing.T) {
		ok(t, os.WriteFile(a.path("m"), bytes.Repeat([]byte("."), 8192), 0o644))
		f, err := os.OpenFile(a.path("m"), os.O_RDWR, 0)
		ok(t, err)
		m, err := syscall.Mmap(int(f.Fd()), 0, 8192, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
		ok(t, err)
		copy(m[5000:], "mapped")
		_, _, e := syscall.Syscall(syscall.SYS_MSYNC, uintptr(unsafe.Pointer(&m[0])), 8192, 4)
		if e != 0 {
			t.Fatal(e)
		}
		got, err := os.ReadFile(b.path("m"))
		ok(t, err)
		if string(got[4999:5007]) != ".mapped." {
			t.Fatalf("%q", got[4999:5007])
		}
		ok(t, syscall.Munmap(m))
		ok(t, f.Close())
	})
	t.Run("a program", func(t *testing.T) {
		self, err := os.ReadFile("/proc/self/exe")
		ok(t, err)
		ok(t, os.WriteFile(a.path("program"), self, 0o755))
		p, err := os.StartProcess(b.path("program"), []string{"program", "-test.run", "^$"}, &os.ProcAttr{})
		ok(t, err)
		s, err := p.Wait()
		ok(t, err)
		if !s.Success() {
			t.Fatal(s)
		}
	})
}

func TestAppend(t *testing.T) {
	c := newCluster(t)
	boxes := []*box{c.box(), c.box(), c.box()}
	const each = 300
	var all sync.WaitGroup
	for i, b := range boxes {
		for j := range 2 {
			all.Go(func() {
				f, err := os.OpenFile(b.path("log"), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
				if err != nil {
					t.Error(err)
					return
				}
				defer f.Close()
				for n := range each {
					fmt.Fprintf(f, "%d.%d %d %s\n", i, j, n, strings.Repeat("x", n))
				}
			})
		}
	}
	all.Wait()
	got, err := os.ReadFile(boxes[0].path("log"))
	ok(t, err)
	last := map[string]int{}
	lines := strings.Split(strings.TrimSuffix(string(got), "\n"), "\n")
	for _, l := range lines {
		var who, x string
		var n int
		fmt.Sscan(l, &who, &n, &x)
		if n != last[who] || len(x) != n {
			t.Fatalf("%s: %.40q after %d", who, l, last[who])
		}
		last[who]++
	}
	if len(lines) != 6*each {
		t.Fatalf("%d lines", len(lines))
	}
}

func setlk(f *os.File, how int, kind int16, start, length int64) error {
	return syscall.FcntlFlock(f.Fd(), how, &syscall.Flock_t{Type: kind, Start: start, Len: length})
}

func TestLocks(t *testing.T) {
	c := newCluster(t)
	a, b := c.box(), c.box()
	open := func(x *box) *os.File {
		f, err := os.OpenFile(x.path("lock"), os.O_RDWR|os.O_CREATE, 0o644)
		ok(t, err)
		return f
	}
	fa, fb := open(a), open(b)
	ok(t, setlk(fa, syscall.F_SETLK, syscall.F_WRLCK, 0, 10))
	is(t, setlk(fb, syscall.F_SETLK, syscall.F_WRLCK, 5, 10), syscall.EAGAIN)
	ok(t, setlk(fb, syscall.F_SETLK, syscall.F_WRLCK, 10, 10))
	got := make(chan error)
	go func() { got <- setlk(fb, syscall.F_SETLKW, syscall.F_WRLCK, 0, 10) }()
	select {
	case err := <-got:
		t.Fatal("it did not wait: ", err)
	case <-time.After(100 * time.Millisecond):
	}
	ok(t, fa.Close()) // which frees it
	ok(t, <-got)
	fa = open(a)
	is(t, setlk(fa, syscall.F_SETLK, syscall.F_RDLCK, 0, 1), syscall.EAGAIN)

	ok(t, syscall.Flock(int(fa.Fd()), syscall.LOCK_EX|syscall.LOCK_NB))
	is(t, syscall.Flock(int(fb.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK)
	ok(t, fa.Close())
	ok(t, syscall.Flock(int(fb.Fd()), syscall.LOCK_SH)) // the close is on its way
	ok(t, fb.Close())

	// Many take turns to count.
	ok(t, os.WriteFile(a.path("count"), []byte("0"), 0o644))
	var all sync.WaitGroup
	for i := range 6 {
		all.Go(func() {
			f, err := os.OpenFile([]*box{a, b}[i%2].path("count"), os.O_RDWR, 0)
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			for range 50 {
				if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
					t.Error(err)
				}
				text := make([]byte, 10)
				n, _ := f.ReadAt(text, 0)
				var v int
				fmt.Sscan(string(text[:n]), &v)
				f.WriteAt([]byte(fmt.Sprint(v+1)), 0)
				syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
			}
		})
	}
	all.Wait()
	text(t, b.path("count"), "300")
}

// TestAtRandom has files that are changed through any of the mounts, one operation at a time, and compared after each
// with what they should be. In between a mount becomes that of a machine started from a point: then it goes on alone.
func TestAtRandom(t *testing.T) {
	for _, forks := range []bool{false, true} {
		t.Run(fmt.Sprint("forks ", forks), func(t *testing.T) {
			c := newCluster(t)
			boxes := []*box{c.box(), c.box(), c.box()}
			ok(t, os.WriteFile(boxes[0].path("f"), nil, 0o644))
			const most = 300000
			want := make([][]byte, len(boxes)) // what each should have
			files := make([]*os.File, len(boxes))
			alone := make([]bool, len(boxes))
			for i, b := range boxes {
				f, err := os.OpenFile(b.path("f"), os.O_RDWR, 0)
				ok(t, err)
				defer f.Close()
				files[i] = f
			}
			r := rand.New(rand.NewPCG(1, 2))
			end := time.Now().Add(6 * time.Second)
			step := 0
			for ; time.Now().Before(end); step++ {
				i := r.IntN(len(boxes))
				f, data := files[i], want[i]
				off, length := r.IntN(most), 1+r.IntN(1<<(1+r.IntN(17)))
				grow := func(to int) {
					if len(data) < to {
						data = append(data, make([]byte, to-len(data))...)
					}
				}
				op := r.IntN(12)
				switch op {
				case 0:
					ok(t, f.Truncate(int64(off)))
					grow(off)
					data = data[:off]
				case 1:
					ok(t, syscall.Fallocate(int(f.Fd()), 3, int64(off), int64(length)))
					if off < len(data) {
						data = bytes.Clone(data)
						clear(data[off:min(off+length, len(data))])
					}
				case 2:
					if info, err := f.Stat(); err != nil || info.Size() != int64(len(data)) {
						t.Fatalf("step %d: size %v, not %d, %v", step, info.Size(), len(data), err)
					}
				case 3:
					if forks && r.IntN(20) == 0 {
						boxes[i].become()
						boxes[i].c.Reconnect()
						alone[i] = true
					}
				case 4, 5, 6:
					b := make([]byte, length)
					for j := range b {
						b[j] = byte(r.Uint32())
					}
					_, err := f.WriteAt(b, int64(off))
					ok(t, err)
					data = bytes.Clone(data)
					grow(off + length)
					copy(data[off:], b)
				default:
					b := make([]byte, length)
					n, err := f.ReadAt(b, int64(off))
					if err != nil && err != io.EOF {
						t.Fatal(err)
					}
					have := data[min(off, len(data)):min(off+length, len(data))]
					if !bytes.Equal(b[:n], have) {
						t.Fatalf("step %d: box %d read %d bytes at %d that are not the %d there should be", step, i, n, off, len(have))
					}
				}
				for j := range want {
					if j == i || !alone[i] && !alone[j] {
						want[j] = data
					}
				}
			}
			for i, b := range boxes {
				text(t, b.path("f"), string(want[i]))
			}
			t.Logf("%d steps, %d branches", step, len(c.s.Volume("v").Branches()))
		})
	}
}

// TestGroup forks two machines that work in one folder together: their forks share a folder of their own, in which
// nothing is missing that either has seen, and the third machine goes on in the first one.
func TestGroup(t *testing.T) {
	c := newCluster(t)
	a, b, other := c.box(), c.box(), c.box()
	v := c.s.Volume("v")
	for _, x := range []*box{a, b, other} {
		ok(t, os.WriteFile(x.path("count"+x.address), nil, 0o644))
	}
	var all sync.WaitGroup
	var over atomic.Bool
	written := make([]string, 3)
	for i, x := range []*box{a, b, other} {
		all.Go(func() {
			f, err := os.OpenFile(x.path("count"+x.address), os.O_APPEND|os.O_WRONLY, 0)
			if err != nil {
				t.Error(err)
				return
			}
			defer f.Close()
			for n := 0; !over.Load(); n++ {
				line := fmt.Sprintln(n)
				if _, err := f.WriteString(line); err != nil {
					t.Error(err)
					return
				}
				written[i] += line
				if got, err := os.ReadFile(x.path("count" + x.address)); err != nil || string(got) != written[i] {
					t.Errorf("machine %d reads %d bytes of its own, not %d, %v", i, len(got), len(written[i]), err)
					return
				}
			}
		})
	}
	for round := range 10 {
		time.Sleep(30 * time.Millisecond)
		name := fmt.Sprint("group", round)
		of := v.Branch(1)
		if round > 0 {
			of = v.Named(fmt.Sprint("group", round-1))
		}
		_, err := v.Freeze(of, name)
		ok(t, err)
		// Each is captured at a moment of its own, while the volume is still.
		for _, x := range []*box{a, b} {
			time.Sleep(time.Duration(rand.IntN(5)) * time.Millisecond)
			ok(t, x.c.Hold(context.Background()))
			x.join(name)
			x.c.Reconnect()
		}
		v.Thaw()
		// They are where they should be when each sees what the other does.
		for i, x := range []*box{a, b} {
			path := fmt.Sprintf("hello%d.%d", round, i)
			ok(t, os.WriteFile(x.path(path), nil, 0o644))
			_, err := os.Stat([]*box{b, a}[i].path(path))
			ok(t, err)
			_, err = os.Stat(other.path(path))
			is(t, err, syscall.ENOENT)
		}
	}
	over.Store(true)
	all.Wait()
	for i, x := range []*box{a, b} {
		text(t, a.path("count"+x.address), written[i])
		text(t, b.path("count"+x.address), written[i])
	}
	text(t, other.path("count"+other.address), written[2])
	if n := len(v.Branches()); n != 11 {
		t.Errorf("%d branches", n)
	}

	// One that has seen more than the group's branch has cannot have it.
	_, err := v.Freeze(v.Branch(1), "late")
	ok(t, err)
	v.Thaw()
	ok(t, os.WriteFile(other.path("after"), nil, 0o644))
	other.join("late")
	other.c.Reconnect()
	if _, err := os.Stat(other.path("after")); err == nil {
		t.Error("it has a file that its branch does not")
	}
}

// TestBusyFork turns a mount again and again into that of a fork while programs work in it, and they must not notice.
func TestBusyFork(t *testing.T) {
	c := newCluster(t)
	b := c.box()
	var all sync.WaitGroup
	var over atomic.Bool
	var steps atomic.Int64
	for i := range 6 {
		all.Go(func() {
			dir := b.path(fmt.Sprint("dir", i))
			if err := os.Mkdir(dir, 0o755); err != nil {
				t.Error(err)
				return
			}
			sum := []byte{}
			for n := 0; !over.Load(); n++ {
				// Each of these would fail if it were done twice, or not at all.
				name, line := filepath.Join(dir, fmt.Sprint(n)), []byte(fmt.Sprintln(i, n))
				f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
				if err != nil {
					t.Error(err)
					return
				}
				f.Write(line)
				f.Close()
				log, err := os.OpenFile(filepath.Join(dir, "log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
				if err != nil {
					t.Error(err)
					return
				}
				if _, err := log.Write(line); err != nil {
					t.Error(err)
				}
				log.Close()
				sum = append(sum, line...)
				if n > 5 {
					if err := os.Remove(filepath.Join(dir, fmt.Sprint(n-5))); err != nil {
						t.Error(err)
						return
					}
				}
				if got, err := os.ReadFile(filepath.Join(dir, "log")); err != nil || !bytes.Equal(got, sum) {
					t.Errorf("the log of %d has %d bytes, not %d, %v", i, len(got), len(sum), err)
					return
				}
				steps.Add(1)
			}
		})
	}
	for range 60 {
		time.Sleep(time.Duration(rand.IntN(100)) * time.Millisecond)
		b.become()
		if rand.IntN(2) == 0 {
			b.c.Reconnect()
		} // or the server finds out
	}
	over.Store(true)
	all.Wait()
	if n := len(c.s.Volume("v").Branches()); n < 20 {
		t.Errorf("%d branches after 60 forks", n)
	}
	if left := names(t, b.path("dir0")); len(slices.Collect(strings.FieldsSeq(left))) > 8 {
		t.Error(left)
	}
	t.Logf("%d rounds of work", steps.Load())
}
