// Package guest is the part inside a machine: a virtax guest service that keeps the mount its config asks for.
package guest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"forkmount/internal/client"
	"forkmount/internal/fuse"
	"forkmount/internal/grpc"
	"forkmount/internal/server"
)

// The moments that virtax tells a guest service of (virtax.init.Hook).
const (
	beforeCapture = iota
	afterStart
	afterWake
)

// Guest is the service.
type Guest struct {
	mu     sync.Mutex
	config string
	mount  *mount
}

type mount struct {
	dir    string
	c      *client.Client
	stop   context.CancelFunc
	over   chan struct{}
	failed error
}

// How long a machine that starts waits for its mount, before its own programs begin.
const patience = 10 * time.Second

// Serve does what virtax's init asks for on a socket, until the context ends.
func Serve(ctx context.Context, socket string) error {
	if err := os.Remove(socket); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	l, err := net.Listen("unix", socket)
	if err != nil {
		return err
	}
	g := &Guest{}
	context.AfterFunc(ctx, func() { l.Close() })
	err = grpc.Serve(l, map[string]func(context.Context, []byte) ([]byte, error){
		"/virtax.init.Guest/Configure": g.configure,
		"/virtax.init.Guest/Hook":      g.hook,
	})
	g.mu.Lock()
	defer g.mu.Unlock()
	g.end()
	if ctx.Err() != nil {
		return nil
	}
	return err
}

// configure is asked when the service starts, when its config was changed, and when the machine has become another one,
// which is no change to the mount: the server finds that out by itself.
func (g *Guest) configure(ctx context.Context, b []byte) ([]byte, error) {
	fields, err := grpc.Fields(b)
	if err != nil {
		return nil, err
	}
	config := ""
	for _, f := range fields {
		if f.Number == 1 {
			config = string(f.Bytes)
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.mount != nil && g.config == config && g.mount.alive() {
		g.mount.c.Reconnect()
		return grpc.AppendInt(nil, 1, 1), nil
	}
	var c server.GuestConfig
	if err := json.Unmarshal([]byte(config), &c); err != nil {
		return nil, fmt.Errorf("the config of the guest service: %w", err)
	}
	if c.Volume == "" || c.Server == "" {
		return nil, errors.New(`the config of the guest service needs "volume" and "server"`)
	}
	if c.Mount == "" {
		c.Mount = "/shared"
	}
	g.end()
	g.config = config
	if g.mount, err = begin(ctx, c); err != nil {
		return nil, err
	}
	return grpc.AppendInt(nil, 1, 1), nil
}

// Dial connects to the server of a config, whose port is 7411 unless it says so.
func Dial(server string) func(context.Context) (net.Conn, error) {
	if _, _, err := net.SplitHostPort(server); err != nil {
		server = net.JoinHostPort(server, "7411")
	}
	return func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "tcp", server)
	}
}

func begin(ctx context.Context, config server.GuestConfig) (*mount, error) {
	running, stop := context.WithCancel(context.Background())
	m := &mount{dir: config.Mount, c: client.New(Dial(config.Server)), stop: stop, over: make(chan struct{})}
	m.c.Forked = func(branch uint64) { log.Printf("this machine was started from a point: it has branch %d now", branch) }
	mounted := make(chan struct{})
	go func() {
		if err := m.c.Run(running); err != nil && running.Err() == nil {
			log.Print(err)
		}
	}()
	go func() {
		defer close(m.over)
		if m.failed = m.c.Ready(running); m.failed == nil {
			m.failed = fuse.Serve(m.c, m.dir, func() {
				branch, _ := m.c.Where()
				log.Printf("%s is mounted, branch %d", m.dir, branch)
				close(mounted)
			})
		}
	}()
	select {
	case <-mounted:
		return m, nil
	case <-m.over:
		stop()
		return nil, fmt.Errorf("no mount at %s: %w", m.dir, m.failed)
	case <-time.After(patience):
		// It goes on trying, and the machine starts without the mount.
		return m, nil
	case <-ctx.Done():
		return m, nil
	}
}

func (m *mount) alive() bool {
	select {
	case <-m.over:
		return false
	default:
		return true
	}
}

func (g *Guest) end() {
	m := g.mount
	if m == nil {
		return
	}
	g.mount = nil
	if err := fuse.Unmount(m.dir); err != nil && !errors.Is(err, syscall.EINVAL) {
		log.Printf("unmount %s: %v", m.dir, err)
	}
	m.c.Bye()
	m.stop()
}

// hook only makes things quicker and safer. What a fork sees is right without it, as long as the server still has the
// version that its point has seen.
func (g *Guest) hook(ctx context.Context, b []byte) ([]byte, error) {
	fields, err := grpc.Fields(b)
	if err != nil {
		return nil, err
	}
	moment := uint64(beforeCapture)
	for _, f := range fields {
		if f.Number == 1 {
			moment = f.Int
		}
	}
	g.mu.Lock()
	m := g.mount
	g.mu.Unlock()
	if m == nil {
		return grpc.AppendInt(nil, 1, 1), nil
	}
	switch moment {
	case beforeCapture:
		ctx, stop := context.WithTimeout(ctx, 4*time.Second) // init gives up after 5
		defer stop()
		if err := m.c.Hold(ctx); err != nil {
			return nil, fmt.Errorf("the server was not told of the capture: %w", err)
		}
	case afterStart, afterWake:
		m.c.Reconnect()
	}
	return grpc.AppendInt(nil, 1, 1), nil
}
