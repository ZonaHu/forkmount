package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"forkmount/internal/grpc"
	"forkmount/internal/server"
)

// The test's own binary is forkmount too, when this is set.
func TestMain(m *testing.M) {
	if os.Getenv("FORKMOUNT_MAIN") != "" {
		if os.Args[1] == "work" {
			work(os.Args[2])
		}
		main()
		return
	}
	os.Exit(m.Run())
}

// world has the programs as they run on a worker and in its machines, and stands in for virtax: it says who has an
// address, and it asks guest services what virtax's init asks them.
type world struct {
	t        *testing.T
	dir      string
	mu       sync.Mutex
	machines map[string]*server.Machine
	server   *process
}

type process struct {
	*exec.Cmd
	input io.Closer
}

func start(t *testing.T, args ...string) *process {
	t.Helper()
	self, err := os.Executable()
	ok(t, err)
	c := exec.Command(self, args...)
	c.Env = append(os.Environ(), "FORKMOUNT_MAIN=1")
	c.Stderr = os.Stderr
	c.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
	input, err := c.StdinPipe()
	ok(t, err)
	ok(t, c.Start())
	return &process{c, input}
}

func ok(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func (w *world) path(name string) string { return filepath.Join(w.dir, name) }

func newWorld(t *testing.T) *world {
	if os.Getuid() != 0 {
		t.Skip("only root can mount")
	}
	w := &world{t: t, dir: t.TempDir(), machines: map[string]*server.Machine{}}
	l, err := net.Listen("unix", w.path("worker.sock"))
	ok(t, err)
	go grpc.Serve(l, map[string]func(context.Context, []byte) ([]byte, error){"/virtax.cluster.Hosted/WhoIs": func(_ context.Context, b []byte) ([]byte, error) {
		f, err := grpc.Fields(b)
		if err != nil {
			return nil, err
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if m := w.machines[string(f[0].Bytes)]; m != nil {
			return server.AppendPlaced(nil, m), nil
		}
		return nil, &grpc.Status{Code: grpc.NotFound, Message: "no machine of this worker has the address"}
	}})
	ok(t, os.WriteFile(w.path("config.json"), []byte(`{"volumes": {"team": {"limit_mib": 512}}, "window_seconds": 1}`), 0o600))
	w.serve()
	t.Cleanup(func() {
		l.Close()
		w.server.Process.Signal(syscall.SIGTERM)
		if err := w.server.Wait(); err != nil {
			t.Error("the server: ", err)
		}
	})
	return w
}

func (w *world) serve() {
	w.server = start(w.t, "serve", "--listen=127.0.0.1", "--config="+w.path("config.json"), "--worker="+w.path("worker.sock"))
}

type inside struct {
	w      *world
	cmd    *process
	mount  string
	config string
	id     string
	init   *grpc.Client
}

// machine is one with the address that it calls from. All the server sees is that the kernel gave it 127.0.0.1, so there
// is one at a time.
func (w *world) machine(id string) *inside {
	w.t.Helper()
	g := &inside{w: w, mount: w.path("mnt-" + id), id: id}
	g.config = fmt.Sprintf(`{"volume": "team", "mount": %q, "server": "127.0.0.1"}`, g.mount)
	w.become(g, id)
	socket := w.path(id + ".sock")
	g.cmd = start(w.t, "guest", socket)
	for range 100 {
		if _, err := os.Stat(socket); err == nil {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	w.t.Cleanup(func() {
		g.cmd.Process.Kill()
		syscall.Unmount(g.mount, syscall.MNT_DETACH)
	})
	g.init = grpc.Dial(socket)
	ok(w.t, g.configure())
	return g
}

func (w *world) become(g *inside, id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	g.id = id
	w.machines["127.0.0.1"] = &server.Machine{ID: id, Name: "name-" + id, Services: map[string]string{"forkmount": g.config}}
}

func (g *inside) ask(method string, message []byte) error {
	ctx, stop := context.WithTimeout(context.Background(), 12*time.Second)
	defer stop()
	b, err := g.init.Call(ctx, "/virtax.init.Guest/"+method, message)
	if err != nil {
		return err
	}
	if f, err := grpc.Fields(b); err != nil || len(f) != 1 || f[0].Number != 1 || f[0].Int != 1 {
		return fmt.Errorf("%s was answered %x", method, b)
	}
	return nil
}

func (g *inside) configure() error {
	return g.ask("Configure", grpc.AppendString(grpc.AppendString(nil, 1, g.config), 2, g.id))
}

func (g *inside) hook(moment uint64) {
	g.w.t.Helper()
	ok(g.w.t, g.ask("Hook", grpc.AppendInt(nil, 1, moment)))
}

func (w *world) ctl(args ...string) string {
	w.t.Helper()
	self, _ := os.Executable()
	c := exec.Command(self, append([]string{"ctl", "--socket", w.path("ctl.sock")}, args...)...)
	c.Env = append(os.Environ(), "FORKMOUNT_MAIN=1")
	b, err := c.CombinedOutput()
	if err != nil {
		return "error: " + string(b)
	}
	return string(b)
}

func (w *world) volume() server.VolumeInfo {
	w.t.Helper()
	var all []server.VolumeInfo
	ok(w.t, json.Unmarshal([]byte(w.ctl("--json", "list")), &all))
	return all[0]
}

func read(t testing.TB, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	ok(t, err)
	return string(b)
}

// TestLife is what a machine goes through: made, captured, started again from its point, merged and gone.
func TestLife(t *testing.T) {
	w := newWorld(t)
	g := w.machine("m1")
	file := func(name string) string { return filepath.Join(g.mount, name) }
	ok(t, os.WriteFile(file("a"), []byte("one"), 0o644))
	g.hook(0) // before-capture
	if v := w.volume(); len(v.Branches) != 1 || len(v.Holds) != 1 || !v.Holds[0].Open || v.Branches[0].Machines[0] != "m1" {
		t.Fatalf("%+v", v)
	}
	w.become(g, "m2") // which is a machine with this one's memory
	ok(t, g.configure())
	g.hook(1)
	ok(t, os.WriteFile(file("a"), []byte("two"), 0o644))
	ok(t, os.WriteFile(file("b"), []byte("new"), 0o644))
	v := w.volume()
	if len(v.Branches) != 2 || v.Branches[1].Of != 1 || v.Branches[1].Machine != "m2" || v.Branches[1].Files != 2 || v.Branches[0].Files != 1 {
		t.Fatalf("%+v", v)
	}
	fork := fmt.Sprint(v.Branches[1].ID)
	if got := w.ctl("diff", "team", fork); got != "changed\t/a\nadded\t/b\n" {
		t.Fatal(got)
	}
	if got := w.ctl("merge", "team", fork, "main"); !strings.HasPrefix(got, "changed\t/a\nadded\t/b\nmerged, version ") {
		t.Fatal(got)
	}
	if got := w.ctl("diff", "team", fork); got != "" {
		t.Fatal(got)
	}
	if got := w.ctl("remove", "team", fork); !strings.Contains(got, "machines use this branch") {
		t.Fatal(got)
	}
	time.Sleep(1200 * time.Millisecond)
	if v := w.volume(); v.Holds[0].Open {
		t.Fatalf("%+v", v)
	}
	w.ctl("forget", "team", fmt.Sprint(v.Holds[0].ID))

	// A new machine has what is in main.
	ok(t, g.cmd.Process.Signal(syscall.SIGTERM))
	ok(t, g.cmd.Wait())
	if entries, _ := os.ReadDir(g.mount); len(entries) != 0 {
		t.Fatal("it is still mounted")
	}
	g = w.machine("m3")
	if a, b := read(t, file("a")), read(t, file("b")); a != "two" || b != "new" {
		t.Fatal(a, b)
	}
	if got := w.ctl("remove", "team", fork); strings.Contains(got, "error") {
		t.Fatal(got)
	}
	if got := w.ctl("detach", "team", "m3"); !strings.Contains(got, "is connected") {
		t.Fatal(got)
	}
	if got := w.ctl("detach", "team", "m1"); got != "" {
		t.Fatal(got)
	}
	if got := w.ctl("list"); !strings.Contains(got, "main") || strings.Contains(got, "KEPT") {
		t.Fatal(got)
	}
	t.Log("\n" + w.ctl("list"))

	// It gets another config, and then a machine without one of its own is refused.
	g.config = strings.Replace(g.config, "mnt-m3", "elsewhere", 1)
	w.become(g, "m3")
	ok(t, g.configure())
	g.mount = w.path("elsewhere")
	if a := read(t, file("a")); a != "two" {
		t.Fatal(a)
	}
	g.config = strings.Replace(g.config, "team", "other", 1)
	w.mu.Lock()
	w.machines["127.0.0.1"].Services["forkmount"] = g.config
	w.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	got := make(chan error, 1)
	go func() { _, err := os.ReadFile(file("a")); got <- err }()
	select {
	case err := <-got:
		t.Fatal("it read a file of a volume that it was not given: ", err)
	case <-time.After(300 * time.Millisecond):
	}
	g.config = strings.Replace(g.config, "other", "team", 1)
	w.become(g, "m3")
	ok(t, <-got)
	ok(t, g.cmd.Process.Signal(syscall.SIGTERM))
	ok(t, g.cmd.Wait())
}

// work appends to four files in a directory until its input ends, and looks at what they have come to.
func work(dir string) {
	over := make(chan struct{})
	go func() { io.Copy(io.Discard, os.Stdin); close(over) }()
	var all sync.WaitGroup
	for i := range 4 {
		all.Go(func() {
			must := func(err error) {
				if err != nil {
					fmt.Fprintln(os.Stderr, "the work: ", err)
					os.Exit(1)
				}
			}
			var want bytes.Buffer
			name := filepath.Join(dir, fmt.Sprint("log", i))
			f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_APPEND|os.O_RDWR, 0o644)
			must(err)
			for n := 0; ; n++ {
				select {
				case <-over:
					must(f.Close())
					got, err := os.ReadFile(name)
					must(err)
					if !bytes.Equal(got, want.Bytes()) {
						must(fmt.Errorf("%s has %d bytes, not the %d it should", name, len(got), want.Len()))
					}
					return
				default:
				}
				line := fmt.Sprintf("%d %s\n", n, strings.Repeat("x", n%5000))
				want.WriteString(line)
				_, err := f.WriteString(line)
				must(err)
				if n%50 == 0 {
					must(f.Sync())
				}
			}
		})
	}
	all.Wait()
	os.Exit(0)
}

// TestTheServerIsKilled again and again, in the middle of work. The programs in the machine only have to wait.
func TestTheServerIsKilled(t *testing.T) {
	w := newWorld(t)
	g := w.machine("m1")
	c := start(t, "work", g.mount)
	for range 8 {
		time.Sleep(300 * time.Millisecond)
		ok(t, w.server.Process.Kill())
		w.server.Wait()
		w.serve()
	}
	ok(t, c.input.Close())
	ok(t, c.Wait())
	if v := w.volume(); len(v.Branches) != 1 {
		t.Errorf("%+v", v)
	}
	ok(t, g.cmd.Process.Signal(syscall.SIGTERM))
	ok(t, g.cmd.Wait())
}

// TestSQLite has many processes count in one database. It needs locks that work and files that are never old.
func TestSQLite(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("there is no python3")
	}
	w := newWorld(t)
	g := w.machine("m1")
	const program = `
import sqlite3, sys
db = sqlite3.connect(sys.argv[1], timeout=60, isolation_level=None)
for i in range(int(sys.argv[2])):
    db.execute("BEGIN IMMEDIATE")
    n = db.execute("SELECT n FROM counter").fetchone()[0]
    db.execute("INSERT INTO seen VALUES (?, ?)", (n, "x" * (n % 700)))
    db.execute("UPDATE counter SET n = ?", (n + 1,))
    db.execute("COMMIT")
`
	path := filepath.Join(g.mount, "db")
	python := func(code string, args ...string) (string, error) {
		b, err := exec.Command("python3", append([]string{"-I", "-c", code}, args...)...).CombinedOutput()
		return strings.TrimSpace(string(b)), err
	}
	out, err := python(`import sqlite3, sys
db = sqlite3.connect(sys.argv[1])
db.executescript("CREATE TABLE counter (n); INSERT INTO counter VALUES (0); CREATE TABLE seen (n PRIMARY KEY, x)")`, path)
	if err != nil {
		t.Fatal(out, err)
	}
	var all sync.WaitGroup
	for range 4 {
		all.Go(func() {
			if out, err := python(program, path, "40"); err != nil {
				t.Error(out, err)
			}
		})
	}
	all.Wait()
	out, err = python(`import sqlite3, sys
db = sqlite3.connect(sys.argv[1])
print(db.execute("SELECT n FROM counter").fetchone()[0], db.execute("SELECT count(*), max(n) FROM seen").fetchone(), db.execute("PRAGMA integrity_check").fetchone()[0])`, path)
	if err != nil || out != "160 (160, 159) ok" {
		t.Fatal(out, err)
	}
	if err := g.cmd.Process.Signal(syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		t.Fatal(err)
	}
	ok(t, g.cmd.Wait())
}

// TestBench runs a program in a mount, for test/bench-local.sh.
func TestBench(t *testing.T) {
	program := os.Getenv("FORKMOUNT_BENCH")
	if program == "" {
		t.Skip("there is nothing to run")
	}
	w := newWorld(t)
	g := w.machine("m1")
	for _, dir := range []string{w.dir, g.mount} {
		b, err := exec.Command(program, dir).CombinedOutput()
		fmt.Printf("%s\n%s", dir, b)
		ok(t, err)
	}
	ok(t, g.cmd.Process.Signal(syscall.SIGTERM))
	ok(t, g.cmd.Wait())
}
