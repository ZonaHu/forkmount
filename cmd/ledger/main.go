// Command ledger is a program that notices when the folder it works in is not the one it remembers.
//
//	ledger DIRECTORY STATUS
//
// It keeps files in DIRECTORY, and remembers in its memory alone what has to be in them. It adds to them, renames and
// removes them, each of which fails when it is done twice or to a file that is not there, and reads them again. Once a
// second it writes to the file STATUS how far it is. When anything is not as it remembers, it says so and ends.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	writers  = 4
	pages    = 12       // how many files each writer has beside its log
	pageSize = 16 << 10 // of each
	longest  = 256 << 10
)

type writer struct {
	dir  string
	log  bytes.Buffer
	turn int
	page map[string][32]byte
}

func (w *writer) path(name string) string { return filepath.Join(w.dir, name) }

// step does one round of work, and answers how many operations that was.
func (w *writer) step() (int, error) {
	w.turn++
	if w.log.Len() > longest {
		if err := os.Rename(w.path("log"), w.path("log.old")); err != nil {
			return 0, err
		}
		w.log.Reset()
	}
	f, err := os.OpenFile(w.path("log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	line := fmt.Sprintf("%d %s\n", w.turn, strings.Repeat("-", w.turn%200))
	_, err = f.WriteString(line)
	if err := errors.Join(err, f.Close()); err != nil {
		return 0, err
	}
	w.log.WriteString(line)

	data := make([]byte, pageSize)
	for i := range data {
		data[i] = byte(rand.Uint32())
	}
	draft, name := w.path("draft"), fmt.Sprint("page", w.turn)
	f, err = os.OpenFile(draft, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return 0, err
	}
	_, err = f.Write(data)
	if err := errors.Join(err, f.Close(), os.Rename(draft, w.path(name))); err != nil {
		return 0, err
	}
	w.page[name] = sha256.Sum256(data)
	if old := fmt.Sprint("page", w.turn-pages); w.turn > pages {
		if err := os.Remove(w.path(old)); err != nil {
			return 0, err
		}
		delete(w.page, old)
	}
	return 10, w.look(w.turn%8 == 0)
}

// look compares what is there with what should be: the log, and the pages or one of them.
func (w *writer) look(all bool) error {
	b, err := os.ReadFile(w.path("log"))
	if err != nil {
		return err
	}
	if !bytes.Equal(b, w.log.Bytes()) {
		return fmt.Errorf("%s has %d bytes that are not the %d it should have", w.path("log"), len(b), w.log.Len())
	}
	for name, sum := range w.page {
		b, err := os.ReadFile(w.path(name))
		if err != nil {
			return err
		}
		if sha256.Sum256(b) != sum {
			return fmt.Errorf("%s has other bytes than were written", w.path(name))
		}
		if !all {
			return nil
		}
	}
	there, err := os.ReadDir(w.dir)
	if err != nil {
		return err
	}
	for _, e := range there {
		if _, ok := w.page[e.Name()]; !ok && e.Name() != "log" && e.Name() != "log.old" {
			return fmt.Errorf("%s is there, and nobody made it", w.path(e.Name()))
		}
	}
	return nil
}

// mounted says whether something is mounted at a directory. Where there is no list of mounts it takes it on trust.
func mounted(dir string) bool {
	b, err := os.ReadFile("/proc/self/mounts")
	return err != nil || strings.Contains(string(b), " "+dir+" ")
}

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: ledger DIRECTORY STATUS")
		os.Exit(2)
	}
	dir, status := os.Args[1], os.Args[2]
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	top := dir
	if os.Getenv("LEDGER_IN") != "" { // work in a directory of the mount
		top = filepath.Join(dir, os.Getenv("LEDGER_IN"))
	}
	for !mounted(dir) {
		time.Sleep(50 * time.Millisecond)
	}
	said := make(chan error, writers)
	var done atomic.Int64
	var all sync.WaitGroup
	for i := range writers {
		w := &writer{dir: filepath.Join(top, fmt.Sprint("writer", i)), page: map[string][32]byte{}}
		all.Go(func() {
			err := os.MkdirAll(w.dir, 0o755)
			for err == nil && ctx.Err() == nil {
				var n int
				n, err = w.step()
				done.Add(int64(n))
				time.Sleep(time.Millisecond)
			}
			if err == nil {
				err = w.look(true)
			}
			if err != nil {
				said <- err
				stop()
			}
		})
	}
	say := func(what string) {
		host, _ := os.Hostname()
		text := fmt.Sprintf("%s %d\n", what, done.Load())
		fmt.Print(host, ": ", text)
		os.WriteFile(status+".new", []byte(text), 0o644)
		os.Rename(status+".new", status)
	}
	for ctx.Err() == nil {
		say("right")
		select {
		case <-ctx.Done():
		case <-time.After(500 * time.Millisecond):
		}
	}
	all.Wait()
	select {
	case err := <-said:
		say("WRONG " + strings.ReplaceAll(err.Error(), "\n", "; "))
		io.WriteString(os.Stderr, err.Error()+"\n")
		os.Exit(1)
	default:
		say("ended")
	}
}
