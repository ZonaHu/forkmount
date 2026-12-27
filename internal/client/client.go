// Package client is a machine's side of a mount: it sends operations and waits for their answers, however often the
// connection, or the machine itself, changes in between.
//
// All that a Client remembers is in the machine's memory, and so in every point of it. A machine that is started from a
// point goes on in the middle of whatever this code was doing. Nothing here may rely on noticing that.
package client

import (
	"bufio"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"forkmount/internal/fs"
	"forkmount/internal/wire"
)

// identity is who the client is, as far as it knows. It is replaced as one, so that no point has half of it.
type identity struct {
	session       fs.SessionID
	branch, epoch uint64
	// seen is the highest version of all answers. It is set before the answer is given to anyone: a point that has a
	// program that knows the answer has the version too.
	seen atomic.Uint64
}

type call struct {
	id     uint64
	op     *fs.Op
	hold   bool
	answer chan *fs.Reply
}

// Client is one mount.
type Client struct {
	dial func(context.Context) (net.Conn, error)
	id   atomic.Pointer[identity]

	mu       sync.Mutex
	next     uint64
	low      uint64 // every request below it was answered
	calls    map[uint64]*call
	out      *wire.Writer // nil while there is no connection
	conn     net.Conn
	broken   error // why there will never be a connection again
	readOnly bool

	heard atomic.Int64
	hurry chan struct{}
	ready chan struct{} // closed at the first welcome, or when there will never be one
	once  sync.Once
	// Forked is called, if set, when the client learns that its machine was started from a point.
	Forked func(branch uint64)

	// For tests, which copy a client at any moment as a point does. Both are called with mu held.
	between  func()
	answered func(*call, *fs.Reply)
}

// ErrBroken is what every operation gives once the server has refused the mount for good.
var ErrBroken = errors.New("the mount cannot go on")

// New is a mount whose connections dial makes. It begins to connect at once.
func New(dial func(context.Context) (net.Conn, error)) *Client {
	c := &Client{dial: dial, next: 1, low: 1, calls: map[uint64]*call{}, hurry: make(chan struct{}, 1), ready: make(chan struct{})}
	var b [16]byte
	rand.Read(b[:])
	c.id.Store(&identity{session: string(b[:])})
	return c
}

// Run keeps a connection until the context ends or the server refuses the client for good, which is the error.
func (c *Client) Run(ctx context.Context) error {
	wait := time.Duration(0)
	said := ""
	for ctx.Err() == nil {
		began := time.Now()
		err := c.connected(ctx)
		if errors.Is(err, ErrBroken) {
			c.mu.Lock()
			c.broken = err
			for id, k := range c.calls {
				delete(c.calls, id)
				k.answer <- fs.Fail(errStale)
			}
			c.mu.Unlock()
			c.once.Do(func() { close(c.ready) })
			return err
		}
		if err != nil && err.Error() != said {
			said = err.Error()
			log.Printf("no connection: %v", err)
		}
		if time.Since(began) > time.Second {
			wait = 0
		}
		select {
		case <-c.hurry:
			wait = 0
		case <-time.After(wait):
			wait = min(max(2*wait, 2*time.Millisecond), 500*time.Millisecond)
		case <-ctx.Done():
		}
	}
	return ctx.Err()
}

// Ready waits until the server has said who the client is.
func (c *Client) Ready(ctx context.Context) error {
	select {
	case <-c.ready:
		c.mu.Lock()
		defer c.mu.Unlock()
		return c.broken
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Reconnect gives up the connection there is, if any, and makes another without waiting.
func (c *Client) Reconnect() {
	c.mu.Lock()
	if c.conn != nil {
		c.conn.Close()
	}
	c.mu.Unlock()
	select {
	case c.hurry <- struct{}{}:
	default:
	}
}

const (
	quiet  = time.Second     // after this long without a word while something is expected, it asks
	silent = 3 * time.Second // and after this long it takes the connection for dead
)

func (c *Client) connected(ctx context.Context) error {
	dialing, cancel := context.WithTimeout(ctx, silent)
	defer cancel()
	conn, err := c.dial(dialing)
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	defer stop()
	out := wire.NewWriter(conn)
	defer out.Close()
	in := bufio.NewReaderSize(conn, 256<<10)

	me := c.id.Load()
	hello := wire.Identity{Protocol: wire.Protocol, Session: me.session, Branch: me.branch, Epoch: me.epoch, Seen: me.seen.Load()}
	out.Send(wire.Hello, hello.Append(nil), nil)
	conn.SetReadDeadline(time.Now().Add(10 * silent)) // the server may be reading a long log
	kind, body, err := wire.Read(in)
	if err != nil {
		return err
	}
	conn.SetReadDeadline(time.Time{})
	switch kind {
	case wire.Refused:
		forGood, why := wire.ReadRefusal(body)
		if forGood {
			return fmt.Errorf("%w: %s", ErrBroken, why)
		}
		return errors.New(why)
	case wire.Welcome:
	default:
		return fs.ErrMalformed
	}
	now, err := wire.ReadIdentity(body)
	if err != nil {
		return err
	}
	you := &identity{session: now.Session, branch: now.Branch, epoch: now.Epoch}
	you.seen.Store(now.Seen)

	c.mu.Lock()
	c.moment()
	c.id.Store(you)
	c.moment()
	c.readOnly = now.ReadOnly
	c.out, c.conn = out, conn
	var again []*call
	for _, k := range c.calls {
		again = append(again, k)
	}
	slices.SortFunc(again, func(a, b *call) int { return int(a.id) - int(b.id) })
	for _, k := range again {
		c.send(k)
	}
	c.heard.Store(time.Now().UnixNano())
	c.mu.Unlock()
	c.once.Do(func() { close(c.ready) })
	if now.Forked && c.Forked != nil {
		c.Forked(now.Branch)
	}
	defer func() {
		c.mu.Lock()
		c.out, c.conn = nil, nil
		c.mu.Unlock()
	}()
	over := make(chan struct{})
	defer close(over)
	go c.watch(conn, out, over)

	for {
		kind, body, err := wire.Read(in)
		if err != nil {
			return err
		}
		c.heard.Store(time.Now().UnixNano())
		if kind != wire.Reply {
			continue
		}
		id, version, p, err := wire.ReadReply(body)
		if err != nil {
			return err
		}
		c.mu.Lock()
		c.moment()
		if version > you.seen.Load() {
			you.seen.Store(version)
		}
		c.moment()
		k := c.calls[id]
		delete(c.calls, id)
		if k != nil && c.answered != nil {
			c.answered(k, p)
		}
		c.moment()
		for c.low < c.next && c.calls[c.low] == nil {
			c.low++
		}
		c.mu.Unlock()
		if k != nil {
			k.answer <- p
		}
	}
}

// watch finds out when nobody is at the other end any more, as in a machine whose address was changed under it.
func (c *Client) watch(conn net.Conn, out *wire.Writer, over chan struct{}) {
	for {
		select {
		case <-over:
			return
		case <-time.After(quiet / 2):
		}
		c.mu.Lock()
		expected := len(c.calls) > 0
		c.mu.Unlock()
		since := time.Since(time.Unix(0, c.heard.Load()))
		switch {
		case !expected && since < 10*silent:
		case since > silent && expected || since > 11*silent:
			conn.Close()
			return
		case since > quiet:
			// Not in this goroutine: Send waits while nothing gets out.
			go out.Send(wire.Ping, nil, nil)
		}
	}
}

func (c *Client) moment() {
	if c.between != nil {
		c.between()
	}
}

// send is called with mu held and a connection there.
func (c *Client) send(k *call) {
	seen := c.id.Load().seen.Load()
	if k.hold {
		c.out.Send(wire.Hold, wire.AppendNumbers(nil, k.id, seen), nil)
		return
	}
	c.out.Send(wire.Request, wire.AppendRequest(nil, k.id, c.low-1, seen, k.op), k.op.Data)
}

func (c *Client) start(k *call) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.broken != nil {
		return c.broken
	}
	if len(c.calls) == 0 {
		c.heard.Store(time.Now().UnixNano()) // from now on it expects to hear something
	}
	k.id = c.next
	c.next++
	c.calls[k.id] = k
	c.moment()
	if c.out != nil {
		c.send(k)
	}
	c.moment()
	return nil
}

// patience is how long an operation goes on after its program got a signal. Programs do not expect that a signal ends
// anything but the wait for a lock, and one that is killed must not hang for ever when there is no server.
const patience = 5 * time.Second

// Do does one operation. It waits as long as it takes, unless the context ends: then it gives up at once if it waits
// for a lock, and after a while if it changes nothing.
func (c *Client) Do(ctx context.Context, o *fs.Op) *fs.Reply { return c.Go(o)(ctx) }

// Go asks for one operation, and answers what waits for it as Do does. The server does the changes that one goroutine
// asks for in their order.
func (c *Client) Go(o *fs.Op) func(context.Context) *fs.Reply {
	k := &call{op: o, answer: make(chan *fs.Reply, 1)}
	if err := c.start(k); err != nil {
		return func(context.Context) *fs.Reply { return fs.Fail(errStale) }
	}
	return func(ctx context.Context) *fs.Reply { return c.wait(ctx, k) }
}

func (c *Client) wait(ctx context.Context, k *call) *fs.Reply {
	o := k.op
	select {
	case p := <-k.answer:
		return p
	case <-ctx.Done():
	}
	waits := o.Kind == fs.Setlk && o.Flags&fs.Wait != 0
	if !waits && (o.Kind.Changes() || o.Kind == fs.Fsync) {
		return <-k.answer
	}
	c.mu.Lock()
	if waits {
		// It may have the lock already. Only the server knows, and it answers.
		k.op.Flags &^= fs.Wait
		if c.out != nil {
			c.out.Send(wire.Cancel, wire.AppendNumbers(nil, k.id), nil)
		}
		c.mu.Unlock()
		if p := <-k.answer; p.Errno != errAgain {
			return p
		}
		return fs.Fail(errInterrupted)
	}
	c.mu.Unlock()
	select {
	case p := <-k.answer:
		return p
	case <-time.After(patience):
	}
	c.mu.Lock()
	delete(c.calls, k.id)
	c.mu.Unlock()
	return fs.Fail(errInterrupted)
}

// Hold tells the server that the machine is about to be captured, and waits until it keeps what the machine has seen.
func (c *Client) Hold(ctx context.Context) error {
	k := &call{hold: true, answer: make(chan *fs.Reply, 1)}
	if err := c.start(k); err != nil {
		return err
	}
	select {
	case p := <-k.answer:
		if p.Errno != 0 {
			return fmt.Errorf("the server answered error %d", p.Errno)
		}
		return nil
	case <-ctx.Done():
		c.mu.Lock()
		delete(c.calls, k.id)
		c.mu.Unlock()
		return ctx.Err()
	}
}

// Bye ends the mount for good.
func (c *Client) Bye() {
	c.mu.Lock()
	out := c.out
	c.mu.Unlock()
	if out != nil {
		out.Send(wire.Bye, nil, nil)
		out.Finish()
	}
}

// ReadOnly says whether the server lets this machine change anything.
func (c *Client) ReadOnly() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readOnly
}

// Where says which branch the mount shows, and the last version it has seen.
func (c *Client) Where() (branch, seen uint64) {
	id := c.id.Load()
	return id.branch, id.seen.Load()
}
