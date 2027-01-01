// Package server is the host service: it finds out which machine calls, gives it its place in its volume, and does
// what it asks.
package server

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"forkmount/internal/fs"
	"forkmount/internal/store"
	"forkmount/internal/wire"
)

// Label is the label of a machine that says which branch it is to have.
const Label = "forkmount.branch"

// VolumeConfig is what the operator says of one volume.
type VolumeConfig struct {
	LimitMiB uint64 `json:"limit_mib"`
	ReadOnly bool   `json:"read_only"`
	// Recent is how many of the latest versions of each branch are kept for machines that were captured without a
	// word, as when the guest service was not running.
	Recent int `json:"recent_versions"`
}

// Config is the host service's config in cluster.toml.
type Config struct {
	Volumes map[string]VolumeConfig `json:"volumes"`
	// GuestService is the name of the guest service whose config says which volume a machine has.
	GuestService string `json:"guest_service"`
	// Dir is where the volumes are. When it is not given, it is the directory that virtax names in
	// VIRTAX_DATA, or that of the config.
	Dir  string `json:"dir"`
	Port int    `json:"port"`
	// WindowSeconds is how long after a machine was told of a capture all versions that it sees are kept, unless a
	// machine from its point shows up sooner. The worker waits at most 10 seconds for all guest services, and then
	// pauses the machine at once.
	WindowSeconds float64 `json:"window_seconds"`
}

// GuestConfig is the guest service's config, which whoever makes a machine gives it.
type GuestConfig struct {
	Volume   string `json:"volume"`
	Mount    string `json:"mount"`
	Server   string `json:"server"`
	ReadOnly bool   `json:"read_only"`
}

// Fill sets what was left out.
func (c *Config) Fill() {
	if c.GuestService == "" {
		c.GuestService = "forkmount"
	}
	if c.Port == 0 {
		c.Port = 7411
	}
	if c.WindowSeconds == 0 {
		c.WindowSeconds = 15
	}
}

type seat struct {
	volume string
	store.Place
}

// Server serves all volumes of one worker.
type Server struct {
	config Config
	who    Identity
	boot   string

	mu      sync.Mutex
	volumes map[string]*store.Volume
	seats   map[seat]*conn
	conns   map[*conn]bool
	thaws   map[*store.Volume]*time.Timer // what ends a freeze that nobody ends
	closed  bool
	all     sync.WaitGroup
}

var goodName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

// New opens every volume in the config. boot names this start of the host.
func New(c Config, who Identity, boot string) (*Server, error) {
	c.Fill()
	s := &Server{config: c, who: who, boot: boot, volumes: map[string]*store.Volume{}, seats: map[seat]*conn{}, conns: map[*conn]bool{}, thaws: map[*store.Volume]*time.Timer{}}
	for name, vc := range c.Volumes {
		if !goodName.MatchString(name) {
			return nil, fmt.Errorf("%q cannot be the name of a volume", name)
		}
		began := time.Now()
		v, err := store.Open(store.Options{Dir: filepath.Join(c.Dir, name), Limit: vc.LimitMiB << 20, Recent: vc.Recent, Boot: boot})
		if err != nil {
			return nil, err
		}
		log.Printf("volume %s: %d branches, opened in %v", name, len(v.Branches()), time.Since(began).Round(time.Millisecond))
		s.volumes[name] = v
		// Whoever was to be captured when the server ended has been by now, or is before this is over.
		for _, h := range v.Holds() {
			if h.Open {
				time.AfterFunc(s.window(), func() { s.keep(v, h) })
			}
		}
	}
	return s, nil
}

func (s *Server) window() time.Duration {
	return time.Duration(s.config.WindowSeconds * float64(time.Second))
}

func (s *Server) keep(v *store.Volume, h *store.Hold) {
	err := v.Keep(h)
	if err == nil {
		// Now that it is known what the point has seen, a crash of the host must not lose it.
		err = v.Sync()
	}
	if err != nil && !errors.Is(err, store.ErrClosed) {
		log.Printf("what machine %s saw at its capture: %v", h.Machine, err)
	}
}

// Volume finds one by its name.
func (s *Server) Volume(name string) *store.Volume { return s.volumes[name] }

// Idle keeps the volumes tidy until the context ends.
func (s *Server) Idle(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
		for name, v := range s.volumes {
			if err := v.Idle(); err != nil {
				log.Printf("volume %s: %v", name, err)
			}
		}
	}
}

// Serve takes connections until the listener is closed.
func (s *Server) Serve(l net.Listener) error {
	for {
		c, err := l.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return nil
			}
			log.Printf("accept: %v", err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		go s.Handle(c)
	}
}

// Close ends all connections and writes the volumes down.
func (s *Server) Close() error {
	s.mu.Lock()
	s.closed = true
	for c := range s.conns {
		c.net.Close()
	}
	s.mu.Unlock()
	for _, v := range s.volumes {
		v.Thaw()
	}
	s.all.Wait()
	var err error
	for _, v := range s.volumes {
		err = errors.Join(err, v.Close())
	}
	return err
}

// refusal is an error that goes to the client. When it is for good, the client does not ask again.
type refusal struct {
	forGood bool
	err     error
}

func (r *refusal) Error() string { return r.err.Error() }
func (r *refusal) Unwrap() error { return r.err }

// admit asks the worker who has an address, and finds the volume that this machine was given.
func (s *Server) admit(ctx context.Context, address string) (*Machine, string, bool, error) {
	m, err := s.who.WhoIs(ctx, address)
	if err != nil {
		return nil, "", false, fmt.Errorf("the worker did not say who %s is: %w", address, err)
	}
	if m == nil {
		return nil, "", false, fmt.Errorf("no machine on this worker has the address %s", address)
	}
	text, ok := m.Services[s.config.GuestService]
	if !ok {
		return nil, "", false, fmt.Errorf("machine %s does not have the guest service %s", m.ID, s.config.GuestService)
	}
	var g GuestConfig
	if err := json.Unmarshal([]byte(text), &g); err != nil {
		return nil, "", false, fmt.Errorf("the config of machine %s: %w", m.ID, err)
	}
	vc, ok := s.config.Volumes[g.Volume]
	if !ok {
		return nil, "", false, fmt.Errorf("there is no volume %q", g.Volume)
	}
	return m, g.Volume, vc.ReadOnly || g.ReadOnly, nil
}

type conn struct {
	s        *Server
	net      net.Conn
	out      *wire.Writer
	volume   string
	v        *store.Volume
	branch   *store.Branch
	session  fs.SessionID
	machine  string
	readOnly bool
	over     chan struct{} // closed when nothing of it is being done any more

	mu      sync.Mutex
	hold    *store.Hold
	seen    uint64 // what the client has said that it has seen
	waiting map[uint64]context.CancelFunc
}

// silence is how long a connection can be quiet before the server asks again who has it. A machine that is removed and
// another one started in its place, with its address and from its point, take longer.
const silence = 10 * time.Millisecond

// Handle serves one connection until it ends.
func (s *Server) Handle(nc net.Conn) {
	c := &conn{s: s, net: nc, over: make(chan struct{}), waiting: map[uint64]context.CancelFunc{}}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		nc.Close()
		return
	}
	s.conns[c] = true
	s.all.Add(1)
	s.mu.Unlock()
	defer func() {
		nc.Close()
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		s.all.Done()
	}()
	c.out = wire.NewWriter(nc)
	defer c.out.Close()
	in := bufio.NewReaderSize(nc, 256<<10)
	nc.SetReadDeadline(time.Now().Add(10 * time.Second))
	kind, body, err := wire.Read(in)
	if err != nil || kind != wire.Hello {
		return
	}
	nc.SetReadDeadline(time.Time{})
	if err := c.welcome(body); err != nil {
		var r *refusal
		forGood := errors.As(err, &r) && r.forGood
		log.Printf("%s: refused: %v", nc.RemoteAddr(), err)
		c.out.Send(wire.Refused, wire.AppendRefusal(nil, forGood, err.Error()), nil)
		c.out.Finish()
		return
	}
	defer func() {
		close(c.over)
		s.mu.Lock()
		if at := c.seat(); s.seats[at] == c {
			delete(s.seats, at)
		}
		s.mu.Unlock()
	}()
	if err := c.serve(in); err != nil {
		log.Printf("machine %s: %v", c.machine, err)
	}
}

func (c *conn) seat() seat {
	return seat{c.volume, store.Place{Branch: c.branch.ID, Session: c.session}}
}

func address(nc net.Conn) string {
	host, _, err := net.SplitHostPort(nc.RemoteAddr().String())
	if err != nil {
		return nc.RemoteAddr().String()
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.String() // without the ::ffff: of an IPv4 address in IPv6
	}
	return host
}

func (c *conn) welcome(body []byte) error {
	hello, err := wire.ReadIdentity(body)
	if err != nil {
		return &refusal{true, err}
	}
	if hello.Protocol != wire.Protocol {
		return &refusal{true, fmt.Errorf("the server speaks version %d, and the client %d", wire.Protocol, hello.Protocol)}
	}
	m, volume, readOnly, err := c.s.admit(context.Background(), address(c.net))
	if err != nil {
		return err
	}
	c.volume, c.v, c.machine, c.readOnly = volume, c.s.volumes[volume], m.ID, readOnly
	// The machine's last connection may still be doing what it was asked. That has to be over before the client asks
	// for the same again. So the seat is taken first, for the place the client remembers.
	if hello.Branch != 0 {
		c.s.unseat(seat{volume, store.Place{Branch: hello.Branch, Session: hello.Session}}, m.ID)
	}
	w, err := c.v.Attach(store.Hello{Session: hello.Session, Branch: hello.Branch, Seen: hello.Seen, Epoch: hello.Epoch, Machine: m.ID, Want: m.Labels[Label]})
	if err != nil {
		// With another label, or with a server that has come back, the next try can be another matter.
		return &refusal{errors.Is(err, store.ErrLost) || errors.Is(err, store.ErrNoVersion), err}
	}
	c.branch, c.session = c.v.Branch(w.Branch), w.Session
	if c.branch == nil {
		return store.ErrNoBranch
	}
	c.s.sit(c)
	c.seen = hello.Seen
	if c.hold = c.v.Holding(w.Place); c.hold != nil {
		c.v.Saw(c.hold, w.Seen, c.seen)
	}
	log.Printf("machine %s (%s) has branch %d of %s at version %d%s", m.ID, m.Name, w.Branch, volume, w.Seen,
		map[bool]string{true: fmt.Sprintf(", started from a point that saw version %d of branch %d", hello.Seen, hello.Branch)}[w.Forked])
	you := wire.Identity{Protocol: wire.Protocol, Session: w.Session, Branch: w.Branch, Seen: w.Seen, Epoch: w.Epoch, Forked: w.Forked, ReadOnly: readOnly}
	return c.out.Send(wire.Welcome, you.Append(nil), nil)
}

// unseat ends the connection of a session if the same machine has it, and waits until it is over.
func (s *Server) unseat(at seat, machine string) {
	s.mu.Lock()
	old := s.seats[at]
	s.mu.Unlock()
	if old != nil && old.machine == machine {
		old.net.Close()
		<-old.over
	}
}

func (s *Server) sit(c *conn) {
	for {
		s.unseat(c.seat(), c.machine)
		s.mu.Lock()
		if s.seats[c.seat()] == nil {
			s.seats[c.seat()] = c
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
	}
}

func (c *conn) serve(in *bufio.Reader) error {
	ctx, cancel := context.WithCancel(context.Background())
	changes := make(chan func(), 256)
	var busy sync.WaitGroup
	busy.Go(func() {
		for f := range changes {
			f()
		}
	})
	defer busy.Wait()
	defer close(changes)
	defer cancel()
	atOnce := make(chan struct{}, 64)
	last := time.Now()
	for {
		kind, body, err := wire.Read(in)
		if err != nil {
			return nil // it went away, as machines do
		}
		if now := time.Now(); now.Sub(last) > silence {
			m, volume, readOnly, err := c.s.admit(ctx, address(c.net))
			if err != nil {
				return err
			}
			if m.ID != c.machine || volume != c.volume || readOnly != c.readOnly {
				return fmt.Errorf("its address belongs to machine %s with volume %s now", m.ID, volume)
			}
		}
		last = time.Now()
		switch kind {
		case wire.Request:
			id, done, seen, o, err := wire.ReadRequest(body)
			if err != nil {
				return err
			}
			c.mu.Lock()
			c.seen = max(c.seen, seen)
			c.mu.Unlock()
			switch {
			case o.Kind == fs.Fsync:
				atOnce <- struct{}{}
				busy.Go(func() { c.fsync(id); <-atOnce })
			case !o.Kind.Changes():
				atOnce <- struct{}{}
				busy.Go(func() { c.query(id, o); <-atOnce })
			default:
				// In the order they came: what a program does one after the other stays so.
				changes <- func() { c.change(ctx, &busy, &fs.Change{Session: c.session, Request: id, Done: done, Op: o}) }
			}
		case wire.Cancel:
			r := fs.Reader{B: body}
			id := r.Uvarint()
			// Behind the request that it cancels.
			changes <- func() {
				c.mu.Lock()
				defer c.mu.Unlock()
				if stop := c.waiting[id]; stop != nil {
					stop()
				}
			}
		case wire.Hold:
			r := fs.Reader{B: body}
			id, seen := r.Uvarint(), r.Uvarint()
			if r.Bad {
				return fs.ErrMalformed
			}
			c.capture(id, seen)
		case wire.Ping:
			c.out.Send(wire.Pong, nil, nil)
		case wire.Bye:
			changes <- func() {
				if err := c.v.Detach(c.seat().Place); err != nil {
					log.Printf("machine %s: %v", c.machine, err)
				}
			}
		default:
			return fs.ErrMalformed
		}
	}
}

func (c *conn) reply(id, version uint64, p *fs.Reply, data []byte) {
	c.mu.Lock()
	h, seen := c.hold, c.seen
	c.mu.Unlock()
	if h != nil {
		c.v.Saw(h, version, seen)
	}
	if p.Attr != nil || p.Entries != nil || data != nil || len(p.Data) == 0 {
		c.out.Send(wire.Reply, wire.AppendReply(nil, id, version, p), data)
		return
	}
	c.out.Send(wire.Reply, wire.AppendReply(nil, id, version, p), p.Data)
}

// failed answers an operation that the volume could not do for a reason of its own.
func (c *conn) failed(id uint64, err error) {
	if !errors.Is(err, store.ErrClosed) {
		log.Printf("machine %s, request %d: %v", c.machine, id, err)
		c.reply(id, c.branch.Head().Version, fs.Fail(syscall.EIO), nil)
	}
	// While the server ends it does not answer. The client asks the next one.
}

func (c *conn) fsync(id uint64) {
	version := c.branch.Head().Version
	if err := c.v.Sync(); err != nil {
		c.failed(id, err)
		return
	}
	c.reply(id, version, &fs.Reply{}, nil)
}

func (c *conn) query(id uint64, o *fs.Op) {
	s := c.branch.Head()
	p := fs.Query(s, c.session, o)
	switch {
	case p.Errno != 0:
	case o.Kind == fs.Statfs:
		p.Was, p.N = c.v.Used()
	case o.Kind == fs.Read:
		n, _ := s.Inodes.Get(o.Ino)
		if o.Off < n.Size {
			data := make([]byte, min(o.Len, wire.MaxData, n.Size-o.Off))
			if err := c.v.Read(n, o.Off, data); err != nil {
				c.failed(id, err)
				return
			}
			c.reply(id, s.Version, p, data)
			return
		}
	}
	c.reply(id, s.Version, p, nil)
}

func (c *conn) change(ctx context.Context, busy *sync.WaitGroup, ch *fs.Change) {
	if c.readOnly && ch.Op.Kind != fs.Open && ch.Op.Kind != fs.Close || c.readOnly && ch.Op.Flags&fs.Truncate != 0 {
		c.reply(ch.Request, c.branch.Head().Version, fs.Fail(syscall.EROFS), nil)
		return
	}
	waits := ch.Op.Kind == fs.Setlk && ch.Op.Flags&fs.Wait != 0
	if !waits {
		c.once(ch)
		return
	}
	// A lock that another has. The wait is not in the log: when the machine is captured in the middle of it, its fork
	// asks again, in a branch where the other machine is not.
	ctx, stop := context.WithCancel(ctx)
	c.mu.Lock()
	c.waiting[ch.Request] = stop
	c.mu.Unlock()
	try := func() (<-chan struct{}, bool) {
		changed := c.v.Changed(c.branch)
		p, version, err := c.v.Change(c.branch, ch)
		if err != nil {
			c.failed(ch.Request, err)
		} else if p.Errno == again && ctx.Err() == nil {
			return changed, true
		} else {
			c.reply(ch.Request, version, p, nil)
		}
		c.mu.Lock()
		delete(c.waiting, ch.Request)
		c.mu.Unlock()
		stop()
		return nil, false
	}
	changed, more := try()
	if !more {
		return
	}
	busy.Go(func() {
		for more {
			select {
			case <-changed:
			case <-ctx.Done():
				c.mu.Lock()
				_, asked := c.waiting[ch.Request]
				delete(c.waiting, ch.Request)
				c.mu.Unlock()
				if asked {
					c.reply(ch.Request, c.branch.Head().Version, fs.Fail(syscall.EAGAIN), nil)
				}
				return
			}
			changed, more = try()
		}
	})
}

const again = 11

func (c *conn) once(ch *fs.Change) {
	p, version, err := c.v.Change(c.branch, ch)
	if err != nil {
		c.failed(ch.Request, err)
		return
	}
	c.reply(ch.Request, version, p, nil)
}

// capture keeps what the machine has seen, from now until its capture is over.
func (c *conn) capture(id, seen uint64) {
	// With mu held: an answer is noted either for the last hold, and then its version is there when this one begins, or
	// for this one.
	c.mu.Lock()
	h, err := c.v.Hold(c.seat().Place, seen)
	if err == nil {
		c.hold = h
	}
	c.mu.Unlock()
	if err != nil {
		c.failed(id, err)
		return
	}
	time.AfterFunc(c.s.window(), func() {
		c.mu.Lock()
		if c.hold == h {
			c.hold = nil
		}
		c.mu.Unlock()
		c.s.keep(c.v, h)
	})
	c.reply(id, c.branch.Head().Version, &fs.Reply{}, nil)
}
