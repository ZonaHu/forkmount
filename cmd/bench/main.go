// Command bench measures what programs feel of a directory: bench DIRECTORY
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

func must(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, "bench:", err)
		os.Exit(1)
	}
}

// latency does something for a second, and says how long it took each time.
func latency(name string, f func(i int)) {
	var took []time.Duration
	for begin := time.Now(); time.Since(begin) < time.Second; {
		at := time.Now()
		f(len(took))
		took = append(took, time.Since(at))
	}
	slices.Sort(took)
	us := func(d time.Duration) float64 { return float64(d) / 1e3 }
	fmt.Printf("%-34s %8.0f us %8.0f us\n", name, us(took[len(took)/2]), us(took[len(took)*99/100]))
}

func throughput(name string, bytes int, f func()) {
	at := time.Now()
	f()
	fmt.Printf("%-34s %8.0f MiB/s\n", name, float64(bytes)/(1<<20)/time.Since(at).Seconds())
}

func main() {
	if len(os.Args) != 2 {
		must(fmt.Errorf("it needs a directory"))
	}
	dir, err := os.MkdirTemp(os.Args[1], "bench")
	must(err)
	defer os.RemoveAll(dir)
	path := func(name string) string { return filepath.Join(dir, name) }
	fmt.Printf("%-34s %11s %11s\n", "", "median", "99%")
	must(os.WriteFile(path("f"), make([]byte, 4096), 0o644))
	latency("stat", func(int) { _, err := os.Stat(path("f")); must(err) })
	block := make([]byte, 4096)
	r, err := os.Open(path("f"))
	must(err)
	latency("read 4 KiB, cached", func(int) { _, err := r.ReadAt(block, 0); must(err) })
	latency("open, read and close 4 KiB", func(int) { _, err := os.ReadFile(path("f")); must(err) })
	latency("make, write and close 4 KiB", func(i int) { must(os.WriteFile(path(fmt.Sprint("n", i)), block, 0o644)) })
	a, err := os.OpenFile(path("log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	must(err)
	latency("append 100 bytes", func(int) { _, err := a.Write(block[:100]); must(err) })
	latency("append 100 bytes and fsync", func(int) { _, err := a.Write(block[:100]); must(err); must(a.Sync()) })
	const size = 256 << 20
	big := make([]byte, 1<<20)
	for i := range big {
		big[i] = byte(i * 7 >> 3)
	}
	w, err := os.Create(path("big"))
	must(err)
	throughput("write 256 MiB", size, func() {
		for range size / len(big) {
			_, err := w.Write(big)
			must(err)
		}
		must(w.Close())
	})
	read := func() {
		f, err := os.Open(path("big"))
		must(err)
		defer f.Close()
		b := make([]byte, 1<<20)
		for range size / len(b) {
			_, err := f.Read(b)
			must(err)
		}
	}
	throughput("read them, not cached", size, read)
	throughput("read them again, cached", size, read)
	at := time.Now()
	var all sync.WaitGroup
	const each, by = 500, 8
	for i := range by {
		all.Go(func() {
			for j := range each {
				must(os.WriteFile(path(fmt.Sprint("p", i, ".", j)), block, 0o644))
			}
		})
	}
	all.Wait()
	fmt.Printf("%-34s %8.0f /s\n", "make small files, 8 at a time", each*by/time.Since(at).Seconds())
}
