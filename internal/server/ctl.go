package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"time"

	"forkmount/internal/fs"
	"forkmount/internal/store"
)

// BranchInfo is what the operator is told of a branch.
type BranchInfo struct {
	ID          uint64    `json:"id"`
	Name        string    `json:"name,omitempty"`
	Of          uint64    `json:"of,omitempty"`
	At          uint64    `json:"at"`
	Version     uint64    `json:"version"`
	Made        time.Time `json:"made"`
	Machine     string    `json:"machine,omitempty"`
	Files       int       `json:"files"`
	Bytes       uint64    `json:"bytes"`
	Machines    []string  `json:"machines"`
	Connections int       `json:"connections"`
}

// HoldInfo is what the operator is told of the versions kept for a capture.
type HoldInfo struct {
	ID       uint64    `json:"id"`
	Branch   uint64    `json:"branch"`
	Machine  string    `json:"machine"`
	At       time.Time `json:"at"`
	First    uint64    `json:"first"`
	Last     uint64    `json:"last"`
	Versions int       `json:"versions"` // how many
	Open     bool      `json:"open"`
}

// VolumeInfo is what the operator is told of a volume.
type VolumeInfo struct {
	Name     string       `json:"name"`
	Used     uint64       `json:"used"`
	Limit    uint64       `json:"limit"`
	Branches []BranchInfo `json:"branches"`
	Holds    []HoldInfo   `json:"holds"`
}

// FrozenAtMost is how long a volume is held still when nobody lets it go.
const FrozenAtMost = time.Minute

func (s *Server) info(name string, v *store.Volume) VolumeInfo {
	i := VolumeInfo{Name: name, Branches: []BranchInfo{}, Holds: []HoldInfo{}}
	i.Used, i.Limit = v.Used()
	for _, b := range v.Branches() {
		h := b.Head()
		bi := BranchInfo{ID: b.ID, Name: b.Name, Of: b.Of, At: b.Base.Version, Version: h.Version, Made: b.Made, Machine: b.Machine,
			Files: h.Inodes.Len() - 1, Bytes: h.Bytes, Machines: v.Machines(b)}
		s.mu.Lock()
		for at := range s.seats {
			if at.volume == name && at.Branch == b.ID {
				bi.Connections++
			}
		}
		s.mu.Unlock()
		i.Branches = append(i.Branches, bi)
	}
	for _, h := range v.Holds() {
		if kept := v.Kept(h); len(kept) > 0 {
			i.Holds = append(i.Holds, HoldInfo{ID: h.ID, Branch: h.Branch, Machine: h.Machine, At: h.At,
				First: kept[0], Last: kept[len(kept)-1], Versions: len(kept), Open: h.Open})
		}
	}
	return i
}

// Control answers the operator on a Unix socket until the listener is closed. Whoever can open the socket may do all.
func (s *Server) Control(l net.Listener) error {
	m := http.NewServeMux()
	handle := func(pattern string, f func(r *http.Request, v *store.Volume) (any, error)) {
		m.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			var answer any
			v := s.volumes[r.PathValue("volume")]
			err := fmt.Errorf("there is no volume %q", r.PathValue("volume"))
			if v != nil || r.PathValue("volume") == "" {
				answer, err = f(r, v)
			}
			w.Header().Set("Content-Type", "application/json")
			if err != nil {
				w.WriteHeader(http.StatusConflict)
				answer = map[string]string{"error": err.Error()}
			}
			json.NewEncoder(w).Encode(answer)
		})
	}
	branch := func(r *http.Request, v *store.Volume, key string) (*store.Branch, error) {
		b := v.Named(r.FormValue(key))
		if b == nil {
			return nil, fmt.Errorf("%w: %q", store.ErrNoBranch, r.FormValue(key))
		}
		return b, nil
	}
	handle("GET /volumes", func(*http.Request, *store.Volume) (any, error) {
		all := []VolumeInfo{}
		for _, name := range slices.Sorted(maps.Keys(s.volumes)) {
			all = append(all, s.info(name, s.volumes[name]))
		}
		return all, nil
	})
	handle("GET /volumes/{volume}", func(r *http.Request, v *store.Volume) (any, error) { return s.info(r.PathValue("volume"), v), nil })
	handle("GET /volumes/{volume}/diff", func(r *http.Request, v *store.Volume) (any, error) {
		b, err := branch(r, v, "branch")
		if err != nil {
			return nil, err
		}
		return v.Diff(b), nil
	})
	handle("POST /volumes/{volume}/merge", func(r *http.Request, v *store.Volume) (any, error) {
		b, err := branch(r, v, "branch")
		if err != nil {
			return nil, err
		}
		into, err := branch(r, v, "into")
		if err != nil {
			return nil, err
		}
		return v.Merge(b, into, r.FormValue("prefer") == "branch")
	})
	handle("POST /volumes/{volume}/freeze", func(r *http.Request, v *store.Volume) (any, error) {
		of, err := branch(r, v, "of")
		if err != nil {
			return nil, err
		}
		if r.FormValue("name") == "" {
			return nil, errors.New("the new branch needs a name")
		}
		b, err := v.Freeze(of, r.FormValue("name"))
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		s.thaws[v] = time.AfterFunc(FrozenAtMost, v.Thaw)
		s.mu.Unlock()
		return map[string]uint64{"id": b.ID, "at": b.Base.Version}, nil
	})
	handle("POST /volumes/{volume}/thaw", func(_ *http.Request, v *store.Volume) (any, error) {
		s.mu.Lock()
		if t := s.thaws[v]; t != nil {
			t.Stop() // or it would cut the next freeze short
		}
		s.mu.Unlock()
		v.Thaw()
		return struct{}{}, nil
	})
	handle("POST /volumes/{volume}/forget", func(r *http.Request, v *store.Volume) (any, error) {
		id, err := strconv.ParseUint(r.FormValue("hold"), 10, 64)
		if err != nil {
			return nil, err
		}
		return struct{}{}, v.Forget(id)
	})
	handle("POST /volumes/{volume}/detach", func(r *http.Request, v *store.Volume) (any, error) {
		return struct{}{}, s.detach(r.PathValue("volume"), v, r.FormValue("machine"))
	})
	handle("POST /volumes/{volume}/remove", func(r *http.Request, v *store.Volume) (any, error) {
		b, err := branch(r, v, "branch")
		if err != nil {
			return nil, err
		}
		s.mu.Lock()
		for at := range s.seats {
			if at.volume == r.PathValue("volume") && at.Branch == b.ID {
				err = store.ErrInUse
			}
		}
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		return struct{}{}, v.Remove(b.ID)
	})
	return (&http.Server{Handler: m, ReadHeaderTimeout: 10 * time.Second}).Serve(l)
}

// detach ends the sessions of a machine that is no more: what it had open is closed, and its locks are free. The server
// cannot know by itself, because a machine that sleeps is as silent.
func (s *Server) detach(volume string, v *store.Volume, machine string) error {
	found := false
	for _, b := range v.Branches() {
		var ids []fs.SessionID
		b.Head().Sessions.All(func(id fs.SessionID, x *fs.Session) bool {
			if x.Machine == machine {
				ids = append(ids, id)
			}
			return true
		})
		for _, id := range ids {
			at := store.Place{Branch: b.ID, Session: id}
			s.mu.Lock()
			connected := s.seats[seat{volume, at}] != nil
			s.mu.Unlock()
			if connected {
				return fmt.Errorf("machine %s is connected", machine)
			}
			if err := v.Detach(at); err != nil {
				return err
			}
			found = true
		}
	}
	if !found {
		return fmt.Errorf("no machine %q has this volume", machine)
	}
	return nil
}

// ListenControl makes the operator's socket. Only root and the service's own user can open it.
func ListenControl(path string) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	return l, os.Chmod(path, 0o600)
}
