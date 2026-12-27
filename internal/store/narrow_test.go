package store

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"forkmount/internal/fs"
)

// TestNarrow has a machine that is captured again and again, with answers on their way to it and requests on their way
// from it. Of each point several machines are started, soon or late. The first has the server give up most of what it
// kept for the point, and it must not give up what another one of them asks for: they look at more or fewer of the answers
// that the point's memory had received and not looked at.
func TestNarrow(t *testing.T) {
	for seed := range seeds(20) {
		t.Run(fmt.Sprint(seed), func(t *testing.T) {
			t.Parallel()
			r := rand.New(rand.NewPCG(seed, 9))
			v := open(t, Options{Dir: t.TempDir(), Recent: 20})
			defer v.Close()
			w, err := v.Attach(Hello{Session: "the session here", Machine: "m"})
			if err != nil {
				t.Fatal(err)
			}
			other, err := v.Attach(Hello{Session: "another session!", Machine: "n"})
			if err != nil {
				t.Fatal(err)
			}
			b := v.Branch(w.Branch)

			var (
				reqs    = map[fs.SessionID]uint64{}
				seen    = w.Seen // what the machine has looked at
				sent    []uint64 // versions of answers on the network
				arrived []uint64 // and of those in the machine's memory that it has not looked at
				said    []uint64 // what requests on the network say it has seen
				knows   = w.Seen // what the server has heard of that
				hold    *Hold
				waiting []func() // machines that are still to be started
				forks   int
				busy    = map[*Hold]int{} // those that had many versions at first, and how many
			)
			change := func(p Place) uint64 {
				reqs[p.Session]++
				// Every change has the same file have other data.
				_, version, err := v.Change(b, &fs.Change{Session: p.Session, Request: reqs[p.Session], Done: reqs[p.Session] - 1,
					Op: &fs.Op{Kind: fs.Setxattr, Ino: fs.Root, Name: "user.x", Name2: fmt.Sprint(r.Uint32())}})
				if err != nil {
					t.Fatal(err)
				}
				return version
			}
			answer := func(version uint64) {
				if hold != nil {
					v.Saw(hold, version, knows)
				}
				sent = append(sent, version)
			}
			step := func() {
				switch r.IntN(7) {
				case 0, 1:
					answer(change(w.Place))
				case 2:
					change(other.Place)
				case 3: // it asks for something that changes nothing
					answer(b.Head().Version)
				case 4:
					n := r.IntN(len(sent) + 1)
					arrived, sent = append(arrived, sent[:n]...), sent[n:]
				case 5:
					n := r.IntN(len(arrived) + 1)
					for _, version := range arrived[:n] {
						seen = max(seen, version)
					}
					arrived = arrived[n:]
					said = append(said, seen)
				case 6:
					n := r.IntN(len(said) + 1)
					for _, version := range said[:n] {
						knows = max(knows, version)
					}
					said = said[n:]
				}
			}
			// Often nothing or little happens between one thing and the next.
			while := func() int { return r.IntN([]int{1, 10, 300}[r.IntN(3)]) }
			for point := range 60 {
				for n := while(); n > 0 || b.Head().Version-seen > 20; n-- {
					step()
				}
				if hold, err = v.Hold(w.Place, seen); err != nil {
					t.Fatal(err)
				}
				for range while() {
					step()
				}
				// Here it is captured.
				memory, unread, epoch := seen, slices.Clone(arrived), uint64(len(v.epochs))
				for i := range 1 + r.IntN(5) {
					knows := memory
					for _, version := range unread[:r.IntN(len(unread)+1)] {
						knows = max(knows, version)
					}
					waiting = append(waiting, func() {
						w, err := v.Attach(Hello{Session: w.Session, Branch: w.Branch, Seen: knows, Epoch: epoch, Machine: fmt.Sprint("fork ", point, " ", i)})
						if err != nil || !w.Forked {
							t.Fatalf("point %d, which had seen %d and may have looked at %v: a machine that has seen %d: %v", point, memory, unread, knows, err)
						}
						if at := v.Branch(w.Branch).Base.Version; at != knows {
							t.Fatalf("a machine that has seen %d has version %d", knows, at)
						}
						forks++
					})
				}
				for range while() {
					step()
				}
				if n := len(v.Kept(hold)); n > 100 {
					busy[hold] = n
				}
				r.Shuffle(len(waiting), func(i, j int) { waiting[i], waiting[j] = waiting[j], waiting[i] })
				for n := r.IntN(len(waiting) + 1); n > 0; n-- {
					waiting[0]()
					waiting = waiting[1:]
				}
				if r.IntN(2) == 0 {
					if err := v.Keep(hold); err != nil { // its time is over
						t.Fatal(err)
					}
					hold = nil
				}
			}
			for _, start := range waiting {
				start()
			}
			most, kept := 0, 0
			for h, n := range busy {
				most += n
				kept += len(v.Kept(h))
			}
			t.Logf("%d machines from 60 points; for the %d busiest %d versions were kept at first and %d in the end", forks, len(busy), most, kept)
			if kept > most/2 {
				t.Error("that is too much")
			}
		})
	}
}
