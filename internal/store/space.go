package store

import (
	"errors"
	"runtime"
	"sync"

	"forkmount/internal/fs"
)

// spaceMax is how much of the data file one Space is at most. It is what stays taken when all but a Block of it was
// overwritten.
const spaceMax = 64 << 10

const classes = spaceMax / fs.Block

var errFull = errors.New("the volume is full")

type region struct {
	off uint64
	len uint32
}

type freed struct {
	region
	at uint64 // how long the log was when nobody could reach it any more
}

// spaces hands out the data file. A Space comes back when the garbage collector finds that nothing leads to it any
// more: no branch, no version that is kept, no read that is under way.
//
// It is not handed out again at once. The log on the disk may be older than the one in memory, and what it says after a
// crash must still be there. So a region waits until a mark in the log, written after it was freed, is on the disk.
type spaces struct {
	mu    sync.Mutex
	free  [classes + 1][]uint64 // offsets, by length in Blocks
	end   uint64                // where nothing was ever handed out
	limit uint64
	used  uint64
	wait  []freed
	log   func() uint64
}

func (s *spaces) get(length int) (*fs.Space, error) {
	want := (min(length, spaceMax) + fs.Block - 1) / fs.Block
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.take(want)
	if !ok {
		return nil, errFull
	}
	s.used += uint64(r.len)
	return s.track(&fs.Space{Off: r.off, Len: r.len}), nil
}

// take finds want Blocks in one piece, or fewer when there is no such piece.
func (s *spaces) take(want int) (region, bool) {
	pop := func(n int) uint64 {
		l := len(s.free[n]) - 1
		off := s.free[n][l]
		s.free[n] = s.free[n][:l]
		return off
	}
	if len(s.free[want]) > 0 {
		return region{pop(want), uint32(want * fs.Block)}, true
	}
	if s.end+uint64(want*fs.Block) <= s.limit {
		off := s.end
		s.end += uint64(want * fs.Block)
		return region{off, uint32(want * fs.Block)}, true
	}
	for n := want + 1; n <= classes; n++ {
		if len(s.free[n]) > 0 {
			off := pop(n)
			s.free[n-want] = append(s.free[n-want], off+uint64(want*fs.Block))
			return region{off, uint32(want * fs.Block)}, true
		}
	}
	for n := want - 1; n > 0; n-- {
		if len(s.free[n]) > 0 {
			return region{pop(n), uint32(n * fs.Block)}, true
		}
	}
	return region{}, false
}

func (s *spaces) track(p *fs.Space) *fs.Space {
	runtime.AddCleanup(p, s.unreachable, region{p.Off, p.Len})
	return p
}

func (s *spaces) unreachable(r region) {
	at := s.log()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.used -= uint64(r.len)
	s.wait = append(s.wait, freed{r, at})
}

// marked hands back what was freed before the mark that is now on the disk.
func (s *spaces) marked(mark uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	keep := s.wait[:0]
	for _, f := range s.wait {
		if f.at <= mark {
			s.release(f.region)
		} else {
			keep = append(keep, f)
		}
	}
	s.wait = keep
}

func (s *spaces) release(r region) {
	n := r.len / fs.Block
	s.free[n] = append(s.free[n], r.off)
}

// found is told of every region in use, in order, when a volume was read, and then of the end.
func (s *spaces) found(used []region) {
	at := uint64(0)
	gap := func(to uint64) {
		for at < to {
			n := min(to-at, spaceMax)
			s.release(region{at, uint32(n)})
			at += n
		}
	}
	for _, r := range used {
		gap(r.off)
		at = r.off + uint64(r.len)
		s.used += uint64(r.len)
	}
	s.end = at
}

func (s *spaces) waiting() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.wait) > 0
}

func (s *spaces) inUse() uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.used
}
