// Package grpc is as much of gRPC as virtax needs of us: calls with one message each way, over Unix sockets.
package grpc

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const maxMessage = 16 << 20

// NotFound is the status of a thing that is not there.
const NotFound = 5

// Status is an answer that is an error.
type Status struct {
	Code    int
	Message string
}

func (s *Status) Error() string { return fmt.Sprintf("%s (gRPC status %d)", s.Message, s.Code) }

func http2Only() *http.Protocols {
	p := &http.Protocols{}
	p.SetUnencryptedHTTP2(true)
	return p
}

func readMessage(r io.Reader) ([]byte, error) {
	var h [5]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(h[1:])
	if h[0] != 0 || n > maxMessage {
		return nil, errors.New("a compressed or endless message")
	}
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return b, err
}

func frame(b []byte) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{0}, uint32(len(b))), b...)
}

// Client calls the server on one socket.
type Client struct{ http *http.Client }

// Dial is a client of the server on a socket. It connects when it is first used.
func Dial(socket string) *Client {
	return &Client{&http.Client{Transport: &http.Transport{
		Protocols: http2Only(),
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", socket)
		},
	}}}
}

// Call makes one call.
func (c *Client) Call(ctx context.Context, method string, message []byte) ([]byte, error) {
	r, err := http.NewRequestWithContext(ctx, "POST", "http://unix"+method, bytes.NewReader(frame(message)))
	if err != nil {
		return nil, err
	}
	r.Header.Set("Content-Type", "application/grpc")
	r.Header.Set("Te", "trailers")
	p, err := c.http.Do(r)
	if err != nil {
		return nil, err
	}
	defer p.Body.Close()
	answer, bad := readMessage(p.Body)
	io.Copy(io.Discard, p.Body)
	said := p.Trailer
	if p.Header.Get("Grpc-Status") != "" {
		said = p.Header
	}
	code, err := strconv.Atoi(said.Get("Grpc-Status"))
	if err != nil {
		return nil, fmt.Errorf("%s answered HTTP %s and no gRPC status", method, p.Status)
	}
	if code != 0 {
		message, err := url.PathUnescape(said.Get("Grpc-Message"))
		if err != nil {
			message = said.Get("Grpc-Message")
		}
		return nil, &Status{code, message}
	}
	return answer, bad
}

// Serve answers calls on a listener until it is closed. An error of a method that is no *Status has code 2, unknown.
func Serve(l net.Listener, methods map[string]func(context.Context, []byte) ([]byte, error)) error {
	s := &http.Server{Protocols: http2Only(), ReadHeaderTimeout: 10 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/grpc")
			w.Header().Set("Trailer", "Grpc-Status, Grpc-Message")
			var answer []byte
			var err error = &Status{12, "there is no method " + r.URL.Path}
			if f := methods[r.URL.Path]; f != nil {
				var message []byte
				if message, err = readMessage(r.Body); err == nil {
					answer, err = f(r.Context(), message)
				}
			}
			code, message := 0, ""
			if err != nil {
				code, message = 2, err.Error()
				if s, ok := errors.AsType[*Status](err); ok {
					code, message = s.Code, s.Message
				}
			} else {
				w.Write(frame(answer))
			}
			w.Header().Set("Grpc-Status", strconv.Itoa(code))
			w.Header().Set("Grpc-Message", url.PathEscape(message))
		})}
	return s.Serve(l)
}

// Field is one field of a protobuf message: a number, or bytes.
type Field struct {
	Number uint64
	Int    uint64
	Bytes  []byte
}

// Fields reads a protobuf message.
func Fields(b []byte) ([]Field, error) {
	bad := errors.New("malformed protobuf")
	var out []Field
	number := func() uint64 {
		v, n := binary.Uvarint(b)
		if n <= 0 {
			b = nil
			return 0
		}
		b = b[n:]
		return v
	}
	for len(b) > 0 {
		key := number()
		f := Field{Number: key >> 3}
		var skip uint64
		switch key & 7 {
		case 0:
			if len(b) == 0 {
				return nil, bad
			}
			f.Int = number()
		case 1:
			skip = 8
		case 2:
			skip = number()
		case 5:
			skip = 4
		default:
			return nil, bad
		}
		if skip > uint64(len(b)) || f.Number == 0 {
			return nil, bad
		}
		if key&7 != 0 {
			f.Bytes, b = b[:skip], b[skip:]
		}
		out = append(out, f)
	}
	return out, nil
}

// AppendString writes a field that is a string, bytes or a message.
func AppendString(b []byte, number uint64, s string) []byte {
	b = binary.AppendUvarint(b, number<<3|2)
	return append(binary.AppendUvarint(b, uint64(len(s))), s...)
}

// AppendInt writes a field that is a number or a bool.
func AppendInt(b []byte, number, v uint64) []byte {
	return binary.AppendUvarint(binary.AppendUvarint(b, number<<3), v)
}
