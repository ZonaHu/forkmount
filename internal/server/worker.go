package server

import (
	"context"
	"errors"
	"time"

	"forkmount/internal/grpc"
)

// Machine is what the worker says of a machine.
type Machine struct {
	ID, Name string
	Labels   map[string]string
	// Services are the guest services it was given through virtax's API, each with its config as JSON. The machine
	// itself has no say in this.
	Services map[string]string
}

// Identity knows which machine has an address. It answers nil when none does.
type Identity interface {
	WhoIs(ctx context.Context, address string) (*Machine, error)
}

// Worker is the virtax worker that runs this host service, by the socket that it gives.
type Worker struct{ c *grpc.Client }

// NewWorker is the worker at a socket.
func NewWorker(socket string) *Worker { return &Worker{grpc.Dial(socket)} }

// WhoIs asks the worker (virtax.cluster.Hosted/WhoIs).
func (w *Worker) WhoIs(ctx context.Context, address string) (*Machine, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	b, err := w.c.Call(ctx, "/virtax.cluster.Hosted/WhoIs", grpc.AppendString(nil, 1, address))
	if s, ok := errors.AsType[*grpc.Status](err); ok && s.Code == grpc.NotFound {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return readPlaced(b)
}

// readPlaced reads a virtax.cluster.Placed: id = 1, inside = 3 { services = 3 { service = 1, config = 2 } }, name = 10,
// labels = 11.
func readPlaced(b []byte) (*Machine, error) {
	m := &Machine{Labels: map[string]string{}, Services: map[string]string{}}
	fields, err := grpc.Fields(b)
	if err != nil {
		return nil, err
	}
	pair := func(b []byte) (one, two string, err error) {
		fields, err := grpc.Fields(b)
		for _, f := range fields {
			switch f.Number {
			case 1:
				one = string(f.Bytes)
			case 2:
				two = string(f.Bytes)
			}
		}
		return one, two, err
	}
	for _, f := range fields {
		switch f.Number {
		case 1:
			m.ID = string(f.Bytes)
		case 10:
			m.Name = string(f.Bytes)
		case 11:
			k, v, err := pair(f.Bytes)
			if err != nil {
				return nil, err
			}
			m.Labels[k] = v
		case 3:
			inside, err := grpc.Fields(f.Bytes)
			if err != nil {
				return nil, err
			}
			for _, f := range inside {
				if f.Number == 3 {
					name, config, err := pair(f.Bytes)
					if err != nil {
						return nil, err
					}
					m.Services[name] = config
				}
			}
		}
	}
	if m.ID == "" {
		return nil, errors.New("the worker named a machine without an id")
	}
	return m, nil
}

// AppendPlaced writes what readPlaced reads. The stand-in for a worker in tests uses it.
func AppendPlaced(b []byte, m *Machine) []byte {
	pair := func(k, v string) string {
		return string(grpc.AppendString(grpc.AppendString(nil, 1, k), 2, v))
	}
	b = grpc.AppendString(grpc.AppendString(b, 1, m.ID), 10, m.Name)
	for k, v := range m.Labels {
		b = grpc.AppendString(b, 11, pair(k, v))
	}
	var inside []byte
	for k, v := range m.Services {
		inside = grpc.AppendString(inside, 3, pair(k, v))
	}
	return grpc.AppendString(b, 3, string(inside))
}
