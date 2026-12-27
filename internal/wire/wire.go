// Package wire is what the server and its clients say to each other: messages with a length, a type and a body.
package wire

import (
	"bufio"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"forkmount/internal/fs"
)

// Protocol is the version of all this. A hello with another one is refused.
const Protocol = 1

// MaxData is the most data that one message carries, and maxMessage the most of anything.
const (
	MaxData    = 1 << 20
	maxMessage = MaxData + 1<<18
)

// The types of message. The first of each side are Hello, and Welcome or Refused.
const (
	Hello   byte = iota + 1 // who the client remembers to be
	Welcome                 // who it is now
	Refused                 // why it cannot be anyone
	Request                 // an operation
	Reply                   // its answer
	Cancel                  // an operation that nobody waits for any more
	Hold                    // the machine is about to be captured
	Ping                    // are you there
	Pong
	Bye // the mount is gone for good
)

// ErrTooLong is what a message gives that nobody would send.
var ErrTooLong = errors.New("a message is too long")

// Read reads one message. The body is the caller's.
func Read(r *bufio.Reader) (byte, []byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, nil, err
	}
	n := binary.LittleEndian.Uint32(h[:])
	if n > maxMessage {
		return 0, nil, ErrTooLong
	}
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return h[4], b, err
}

// Writer sends messages from many goroutines, as many at a time as have come together.
type Writer struct {
	mu   sync.Mutex
	some *sync.Cond
	out  net.Buffers
	size int
	err  error
	over chan struct{}
}

// NewWriter sends to a connection until Close, or until that fails, which closes the connection.
func NewWriter(c net.Conn) *Writer {
	w := &Writer{over: make(chan struct{})}
	w.some = sync.NewCond(&w.mu)
	go func() {
		defer close(w.over)
		w.mu.Lock()
		defer w.mu.Unlock()
		for {
			for len(w.out) == 0 && w.err == nil {
				w.some.Wait()
			}
			if len(w.out) == 0 {
				c.Close()
				return
			}
			out := w.out
			w.out, w.size = nil, 0
			w.some.Broadcast()
			w.mu.Unlock()
			_, err := out.WriteTo(c)
			w.mu.Lock()
			if err != nil {
				w.err, w.out = err, nil
				w.some.Broadcast()
			}
		}
	}()
	return w
}

// Send queues a message whose body is head and then data. They must not be changed after. When much is waiting to be
// sent already, it waits too.
func (w *Writer) Send(kind byte, head, data []byte) error {
	h := make([]byte, 5, 5+len(head))
	binary.LittleEndian.PutUint32(h, uint32(len(head)+len(data)))
	h[4] = kind
	w.mu.Lock()
	defer w.mu.Unlock()
	for w.size > 8<<20 && w.err == nil {
		w.some.Wait()
	}
	if w.err != nil {
		return w.err
	}
	w.out = append(w.out, append(h, head...))
	if len(data) > 0 {
		w.out = append(w.out, data)
	}
	w.size += len(head) + len(data)
	w.some.Broadcast()
	return nil
}

// Close sends what is queued, and closes the connection.
func (w *Writer) Close() {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.err == nil {
		w.err = net.ErrClosed
	}
	w.some.Broadcast()
}

// Finish is Close, and waits until all has been sent, or for a second.
func (w *Writer) Finish() {
	w.Close()
	select {
	case <-w.over:
	case <-time.After(time.Second):
	}
}

// Identity is the body of Hello and of Welcome.
type Identity struct {
	Protocol, Branch, Seen, Epoch uint64
	Session                       fs.SessionID
	Forked, ReadOnly              bool
}

// Append writes it.
func (i *Identity) Append(b []byte) []byte {
	var flags uint64
	if i.Forked {
		flags |= 1
	}
	if i.ReadOnly {
		flags |= 2
	}
	for _, v := range [...]uint64{i.Protocol, i.Branch, i.Seen, i.Epoch, flags} {
		b = binary.AppendUvarint(b, v)
	}
	return fs.AppendString(b, i.Session)
}

// ReadIdentity reads one.
func ReadIdentity(b []byte) (Identity, error) {
	r := fs.Reader{B: b}
	i := Identity{Protocol: r.Uvarint(), Branch: r.Uvarint(), Seen: r.Uvarint(), Epoch: r.Uvarint()}
	flags := r.Uvarint()
	i.Forked, i.ReadOnly = flags&1 != 0, flags&2 != 0
	i.Session = r.String()
	if r.Bad || len(i.Session) != 16 {
		return i, fs.ErrMalformed
	}
	return i, nil
}

// AppendRequest writes a request without its data. Everything up to request done was answered, and seen is the highest
// version that the client knows of.
func AppendRequest(b []byte, id, done, seen uint64, o *fs.Op) []byte {
	return o.Append(AppendNumbers(b, id, done, seen))
}

// ReadRequest reads one, with its data.
func ReadRequest(b []byte) (id, done, seen uint64, o *fs.Op, err error) {
	r := fs.Reader{B: b}
	id, done, seen = r.Uvarint(), r.Uvarint(), r.Uvarint()
	if r.Bad || id == 0 {
		return 0, 0, 0, nil, fs.ErrMalformed
	}
	o, rest, err := fs.ReadOp(r.B)
	if err != nil {
		return 0, 0, 0, nil, err
	}
	o.Data = rest
	return id, done, seen, o, nil
}

// AppendReply writes a reply without its data.
func AppendReply(b []byte, id, version uint64, p *fs.Reply) []byte {
	return p.Append(binary.AppendUvarint(binary.AppendUvarint(b, id), version))
}

// ReadReply reads one, with its data.
func ReadReply(b []byte) (id, version uint64, p *fs.Reply, err error) {
	r := fs.Reader{B: b}
	id, version = r.Uvarint(), r.Uvarint()
	if r.Bad {
		return 0, 0, nil, fs.ErrMalformed
	}
	p, err = fs.ReadReply(r.B)
	return id, version, p, err
}

// AppendNumbers writes numbers, as in the bodies of Cancel and Hold.
func AppendNumbers(b []byte, vs ...uint64) []byte {
	for _, v := range vs {
		b = binary.AppendUvarint(b, v)
	}
	return b
}

// AppendRefusal writes why someone is refused, and whether asking again is of no use.
func AppendRefusal(b []byte, forGood bool, why string) []byte {
	if forGood {
		return append(append(b, 1), why...)
	}
	return append(append(b, 0), why...)
}

// ReadRefusal reads it.
func ReadRefusal(b []byte) (forGood bool, why string) {
	if len(b) == 0 {
		return false, "no reason given"
	}
	return b[0] == 1, string(b[1:])
}
