package client

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math/rand/v2"
	"net"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"forkmount/internal/fs"
	"forkmount/internal/server"
)

// cluster is a server with machines that exist only as addresses.
type cluster struct {
	t      testing.TB
	config server.Config

	mu       sync.Mutex
	s        *server.Server
	boot     int
	machines map[string]*server.Machine
	next     int
	cut      int // connections are cut after up to so many bytes, if it is not 0
}

func newCluster(t testing.TB, config server.VolumeConfig) *cluster {
	log.SetOutput(io.Discard)
	if os.Getenv("FORKMOUNT_LOG") != "" {
		log.SetOutput(os.Stderr)
		log.SetFlags(log.Lmicroseconds)
	}
	c := &cluster{t: t, machines: map[string]*server.Machine{}}
	c.config = server.Config{Dir: t.TempDir(), Volumes: map[string]server.VolumeConfig{"v": config}, WindowSeconds: 0.2}
	c.start()
	t.Cleanup(func() { c.s.Close() })
	return c
}

func (c *cluster) start() {
	s, err := server.New(c.config, c, fmt.Sprint(c.boot))
	if err != nil {
		c.t.Fatal(err)
	}
	c.s = s
}

// restart ends the server and starts it again. Machines cannot connect meanwhile.
func (c *cluster) restart() {
	c.mu.Lock()
	defer c.mu.Unlock()
	// Without the lock its last questions to WhoIs would wait for this.
	s := c.s
	c.s = nil
	c.mu.Unlock()
	err := s.Close()
	c.mu.Lock()
	if err != nil {
		c.t.Error(err)
	}
	c.start()
}

func (c *cluster) WhoIs(_ context.Context, address string) (*server.Machine, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.machines[address], nil
}

// machine makes one, and answers how it connects.
func (c *cluster) machine(labels map[string]string) (string, func(context.Context) (net.Conn, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next++
	address := fmt.Sprintf("10.0.%d.%d", c.next>>8, c.next&255)
	c.machines[address] = &server.Machine{ID: fmt.Sprint("m", c.next), Labels: labels, Services: map[string]string{"forkmount": `{"volume":"v"}`}}
	return address, func(context.Context) (net.Conn, error) { return c.dial(address) }
}

func (c *cluster) dial(address string) (net.Conn, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.s == nil {
		return nil, errors.New("the server is not there")
	}
	ours, theirs := net.Pipe()
	left := &budget{left: 1 << 60}
	if c.cut > 0 {
		left.left = rand.IntN(c.cut)
	}
	go c.s.Handle(&conn{theirs, address, left})
	return &conn{ours, "10.0.0.0", left}, nil
}

// budget is how many bytes a connection has left, both ways together.
type budget struct {
	mu   sync.Mutex
	left int
}

type conn struct {
	net.Conn
	from string
	*budget
}

func (c *conn) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.ParseIP(c.from), Port: 1} }

func (c *conn) Write(b []byte) (int, error) {
	c.mu.Lock()
	n := min(len(b), c.left)
	c.left -= n
	c.mu.Unlock()
	n, err := c.Conn.Write(b[:n])
	if err == nil && n < len(b) {
		c.Close()
		return n, net.ErrClosed
	}
	return n, err
}

// thread is a program's thread: it has a directory of its own, and does one thing after another that would answer
// something else if it were done twice, or not at all.
type thread struct {
	dir   uint64
	files map[string]*file
}

type file struct {
	ino  uint64
	data []byte
}

// program is what a machine runs. All of its memory is here and in its client, and is copied under the client's lock.
type program struct {
	t       testing.TB
	c       *Client
	threads []*thread
	left    int // how many operations it has still to do
	idle    chan int
	over    chan struct{}
	failed  error
	fork    func(p *program) // called at every step
	hold    bool             // it can be captured only when it has said so
	held    bool             // it has, and the server has heard it
	again   chan struct{}    // it was captured, and will be again
}

func (p *program) clone(dial func(context.Context) (net.Conn, error), left int) *program {
	was := p.c
	me := was.id.Load()
	c := New(dial)
	id := &identity{session: me.session, branch: me.branch, epoch: me.epoch}
	id.seen.Store(me.seen.Load())
	c.id.Store(id)
	c.next, c.low = was.next, was.low
	n := &program{t: p.t, c: c, left: left}
	for _, th := range p.threads {
		files := map[string]*file{}
		for name, f := range th.files {
			files[name] = &file{f.ino, bytes.Clone(f.data)}
		}
		n.threads = append(n.threads, &thread{th.dir, files})
	}
	n.attach()
	busy := map[int]bool{}
	for id, k := range was.calls {
		if k.hold {
			c.calls[id] = &call{id: id, hold: true, answer: make(chan *fs.Reply, 1)}
			continue
		}
		o := *k.op
		c.calls[id] = &call{id: id, op: &o, answer: make(chan *fs.Reply, 1)}
		busy[int(o.Owner)] = true
	}
	for i := range n.threads {
		if !busy[i] {
			n.idle <- i
		}
	}
	return n
}

func (p *program) attach() {
	p.idle = make(chan int, len(p.threads))
	p.over = make(chan struct{})
	p.again = make(chan struct{}, 1)
	p.c.answered = p.answered
	p.c.between = func() {
		if p.fork != nil {
			p.fork(p)
		}
	}
}

// answered is the moment in which a thread gets to know what came of its operation.
func (p *program) answered(k *call, r *fs.Reply) {
	if k.hold {
		return
	}
	i := int(k.op.Owner)
	th, o := p.threads[i], k.op
	if err := th.learn(o, r); err != nil && p.failed == nil {
		p.failed = fmt.Errorf("thread %d, request %d, %d of %q: %w", i, k.id, o.Kind, o.Name, err)
	}
	p.idle <- i
}

func (t *thread) learn(o *fs.Op, r *fs.Reply) error {
	if r.Errno != 0 {
		return fmt.Errorf("answered error %d", r.Errno)
	}
	var f *file
	for _, x := range t.files {
		if x.ino == o.Ino {
			f = x
		}
	}
	switch o.Kind {
	case fs.Create:
		t.files[o.Name] = &file{ino: r.Attr.Ino}
	case fs.Unlink:
		delete(t.files, o.Name)
	case fs.Rename:
		t.files[o.Name2] = t.files[o.Name]
		delete(t.files, o.Name)
	case fs.Write:
		if o.Flags&fs.Append != 0 {
			f.data = append(f.data, o.Data...)
		} else {
			f.data = append(f.data[:o.Off], append(bytes.Clone(o.Data), f.data[min(int(o.Off)+len(o.Data), len(f.data)):]...)...)
		}
		if r.Attr.Size != uint64(len(f.data)) {
			return fmt.Errorf("the file has %d bytes, not %d", r.Attr.Size, len(f.data))
		}
	case fs.Getattr:
		if r.Attr.Size != uint64(len(f.data)) {
			return fmt.Errorf("the file has %d bytes, not %d", r.Attr.Size, len(f.data))
		}
	case fs.Read:
		if want := f.data[min(int(o.Off), len(f.data)):min(int(o.Off+o.Len), len(f.data))]; !bytes.Equal(r.Data, want) {
			return fmt.Errorf("read %d bytes that are not the %d that were written", len(r.Data), len(want))
		}
	}
	return nil
}

func (t *thread) next(i int) *fs.Op {
	names := slices.Sorted(maps.Keys(t.files))
	o := &fs.Op{Owner: uint64(i)}
	if len(names) == 0 || len(names) < 4 && rand.IntN(6) == 0 {
		o.Kind, o.Ino, o.Name, o.Mode, o.Flags = fs.Create, t.dir, fmt.Sprintf("%x", rand.Uint64()), 0o644, fs.NoReplace
		return o
	}
	name := names[rand.IntN(len(names))]
	f := t.files[name]
	data := make([]byte, 1+rand.IntN(1<<(1+rand.IntN(14))))
	for i := range data {
		data[i] = byte(rand.Uint32())
	}
	switch rand.IntN(8) {
	case 0:
		if len(names) > 1 {
			o.Kind, o.Ino, o.Name = fs.Unlink, t.dir, name
			return o
		}
		fallthrough
	case 1:
		o.Kind, o.Ino, o.Ino2, o.Name, o.Name2, o.Flags = fs.Rename, t.dir, t.dir, name, fmt.Sprintf("%x", rand.Uint64()), fs.NoReplace
	case 2:
		o.Kind, o.Ino = fs.Getattr, f.ino
	case 3, 4:
		o.Kind, o.Ino, o.Off, o.Len = fs.Read, f.ino, rand.Uint64N(uint64(len(f.data)+1)), rand.Uint64N(40000)
	case 5:
		o.Kind, o.Ino, o.Off, o.Data = fs.Write, f.ino, rand.Uint64N(uint64(len(f.data)+1)), data
	default:
		o.Kind, o.Ino, o.Flags, o.Data = fs.Write, f.ino, fs.Append, data
	}
	return o
}

// run does what is left to do, and then looks at every file.
func (p *program) run() error {
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	gone := make(chan error, 1)
	go func() { gone <- p.c.Run(ctx) }()
	if p.hold {
		var holding sync.WaitGroup
		holding.Go(func() {
			for p.c.Hold(ctx) == nil {
				p.c.mu.Lock()
				p.held = true
				p.c.mu.Unlock()
				select {
				case <-p.again:
				case <-ctx.Done():
				}
			}
		})
		defer holding.Wait()
		defer stop()
	}
	bad := func() error {
		p.c.mu.Lock()
		defer p.c.mu.Unlock()
		return p.failed
	}
	for busy := len(p.threads); busy > 0; {
		var i int
		select {
		case i = <-p.idle:
		case err := <-gone:
			return err
		case <-time.After(20 * time.Second):
			return errors.New("nothing has moved for a long time")
		}
		p.c.mu.Lock()
		o := p.threads[i].next(i)
		p.left--
		done := p.left < 0 || p.failed != nil
		p.c.mu.Unlock()
		if done {
			busy--
			continue
		}
		if err := p.c.start(&call{op: o, answer: make(chan *fs.Reply, 1)}); err != nil {
			return err
		}
	}
	if err := bad(); err != nil {
		return err
	}
	p.c.mu.Lock()
	p.c.between, p.c.answered = nil, nil
	p.c.mu.Unlock()
	for i, th := range p.threads {
		l := p.c.Do(ctx, &fs.Op{Kind: fs.Readdir, Ino: th.dir, Len: 1000})
		if len(l.Entries) != len(th.files) {
			return fmt.Errorf("thread %d has %d files, not %d", i, len(l.Entries), len(th.files))
		}
		for name, f := range th.files {
			r := p.c.Do(ctx, &fs.Op{Kind: fs.Read, Ino: f.ino, Len: 1 << 20})
			if !bytes.Equal(r.Data, f.data) {
				return fmt.Errorf("thread %d: %s has %d bytes that are not the %d that were written", i, name, len(r.Data), len(f.data))
			}
		}
	}
	p.c.Bye()
	return nil
}

func begin(t testing.TB, c *cluster, threads, left int) *program {
	_, dial := c.machine(nil)
	p := &program{t: t, c: New(dial), left: left}
	ctx, stop := context.WithCancel(context.Background())
	over := make(chan struct{})
	go func() { p.c.Run(ctx); close(over) }()
	for i := range threads {
		r := p.c.Do(ctx, &fs.Op{Kind: fs.Mkdir, Ino: fs.Root, Name: fmt.Sprint("thread", i), Mode: 0o755})
		if r.Errno != 0 {
			t.Fatal(r.Errno)
		}
		p.threads = append(p.threads, &thread{dir: r.Attr.Ino, files: map[string]*file{}})
	}
	stop()
	<-over
	p.attach()
	for i := range threads {
		p.idle <- i
	}
	return p
}

func rounds() int {
	n, _ := strconv.Atoi(os.Getenv("FORKMOUNT_ROUNDS"))
	return max(n, 1)
}

// TestForkAnywhere copies a machine at any moment of its work, also a copy, and also while connections break and the
// server starts anew. Every machine must find each of its operations done exactly once, and see nothing of the others.
//
// A server that starts anew has only those versions that it promised to keep. So with such a one, machines say that they
// will be captured, as virtax has them do. Otherwise they are copied without a word.
func TestForkAnywhere(t *testing.T) {
	for _, x := range []struct {
		name    string
		cut     int
		restart time.Duration
	}{{"quiet", 0, 0}, {"bad network", 60000, 0}, {"server restarts", 0, 30 * time.Millisecond}, {"both", 60000, 200 * time.Millisecond}} {
		t.Run(x.name, func(t *testing.T) {
			t.Parallel()
			for range rounds() {
				c := newCluster(t, server.VolumeConfig{LimitMiB: 512})
				if x.restart > 0 {
					c.s.Close()
					c.config.WindowSeconds = 60
					c.start()
				}
				work := 800
				if x.cut == 0 {
					work = 4000 // it is quick
				}
				p := begin(t, c, 4, work)
				p.hold = x.restart > 0
				c.cut = x.cut
				var all sync.WaitGroup
				var count sync.Mutex
				forks := 0
				var fork func(*program)
				fork = func(p *program) {
					if rand.IntN(60) > 0 || p.hold && !p.held {
						return
					}
					count.Lock()
					defer count.Unlock()
					if forks == 60 {
						return
					}
					forks++
					if p.hold {
						p.held = false
						p.again <- struct{}{}
					}
					_, dial := c.machine(nil)
					n := p.clone(dial, 20+rand.IntN(100))
					n.fork, n.hold = fork, p.hold
					all.Go(func() {
						if err := n.run(); err != nil {
							t.Error("a fork: ", err)
						}
					})
				}
				p.fork = fork
				ended := make(chan struct{})
				if x.restart > 0 {
					all.Go(func() {
						// The server is there at least as long as it was away, or machines that try to connect twice a
						// second hardly ever find it.
						for up := x.restart; ; {
							select {
							case <-ended:
								return
							case <-time.After(up):
							}
							began := time.Now()
							c.restart()
							up = max(x.restart, time.Since(began))
						}
					})
				}
				if err := p.run(); err != nil {
					t.Error("the first machine: ", err)
				}
				close(ended)
				all.Wait()
				if forks < 30 {
					t.Errorf("only %d forks", forks)
				}
				if b := len(c.s.Volume("v").Branches()); b < forks/2 {
					t.Errorf("%d branches for %d forks", b, forks)
				}
			}
		})
	}
}

// TestHold has a server that keeps few versions by itself, which are gone after a moment. A machine that said it would be
// captured can be copied at any moment from then on, and the copy can come late.
func TestHold(t *testing.T) {
	c := newCluster(t, server.VolumeConfig{LimitMiB: 256, Recent: 40})
	p := begin(t, c, 4, 6000)
	var all sync.WaitGroup
	holding, forks := false, 0
	p.fork = func(p *program) {
		if !holding || rand.IntN(30) > 0 {
			return
		}
		forks++
		holding = false // it is captured once
		_, dial := c.machine(nil)
		n := p.clone(dial, 50)
		all.Go(func() {
			time.Sleep(time.Duration(rand.IntN(400)) * time.Millisecond) // before or after the window has ended
			if err := n.run(); err != nil {
				t.Error("a fork: ", err)
			}
		})
	}
	ended := make(chan struct{})
	all.Go(func() {
		for {
			select {
			case <-ended:
				return
			case <-time.After(10 * time.Millisecond):
			}
			// A machine is captured once for each time it was told, and is not told of the next before that is over.
			p.c.mu.Lock()
			holding = false
			p.c.mu.Unlock()
			if err := p.c.Hold(context.Background()); err != nil {
				t.Error(err)
				return
			}
			p.c.mu.Lock()
			holding = true
			p.c.mu.Unlock()
		}
	})
	if err := p.run(); err != nil {
		t.Error("the machine: ", err)
	}
	close(ended)
	all.Wait()
	if forks < 5 {
		t.Errorf("only %d forks", forks)
	}
}
