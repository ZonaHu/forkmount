package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"forkmount/internal/fs"
	"forkmount/internal/server"
	"forkmount/internal/store"
)

const ctlUsage = `forkmount ctl [--socket FILE] [--json] COMMAND

  list                                volumes, their branches, and what is kept for points
  diff VOLUME BRANCH                  what a branch has changed since it was made
  merge [--prefer-branch] VOLUME BRANCH INTO
                                      bring those changes into the branch it was made from, all at once
  freeze VOLUME BRANCH NAME           hold the whole volume still, and make the branch NAME of what is there
  thaw VOLUME                         let it go on (it does so by itself after a minute)
  forget VOLUME HOLD                  give up what is kept for a point that is no more
  detach VOLUME MACHINE               close the files and free the locks of a machine that was deleted
  remove VOLUME BRANCH                delete a branch that no machine uses

A BRANCH is a number or a name. The socket is ctl.sock where the volumes are, by default those of a host service with
the name forkmount.
`

// controlSocket is where the server of a host service listens: in the data directory that virtax gives a service from
// 0.1.26 on, or in the service's own. It goes by the socket, because an older virtax may have a volume with the name data.
func controlSocket(service string) string {
	socket := filepath.Join(service, "data", "ctl.sock")
	if _, err := os.Stat(socket); err == nil {
		return socket
	}
	return filepath.Join(service, "ctl.sock")
}

type control struct {
	http *http.Client
	json bool
}

func (c *control) call(ctx context.Context, method, path string, form url.Values, into any) error {
	r, err := http.NewRequestWithContext(ctx, method, "http://ctl"+path+"?"+form.Encode(), nil)
	if err != nil {
		return err
	}
	p, err := c.http.Do(r)
	if err != nil {
		return err
	}
	defer p.Body.Close()
	b, err := io.ReadAll(p.Body)
	if err != nil {
		return err
	}
	if p.StatusCode != http.StatusOK {
		var said struct{ Error string }
		if json.Unmarshal(b, &said) == nil && said.Error != "" {
			return errors.New(said.Error)
		}
		return errors.New(p.Status)
	}
	if c.json {
		os.Stdout.Write(b)
		return nil
	}
	return json.Unmarshal(b, into)
}

func ctl(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("ctl", flag.ExitOnError)
	f.Usage = func() { fmt.Fprint(os.Stderr, ctlUsage) }
	socket := f.String("socket", controlSocket("/var/lib/virtax/services/host/forkmount"), "")
	c := &control{}
	f.BoolVar(&c.json, "json", false, "")
	f.Parse(args)
	c.http = &http.Client{Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", *socket)
	}}}
	args = f.Args()
	if len(args) == 0 || args[0] == "help" {
		f.Usage()
		return nil
	}
	command := args[0]
	args = args[1:]
	prefer := ""
	if len(args) > 0 && args[0] == "--prefer-branch" {
		prefer, args = "branch", args[1:]
	}
	need, known := map[string]int{"list": 0, "diff": 2, "merge": 3, "freeze": 3, "thaw": 1, "forget": 2, "detach": 2, "remove": 2}[command]
	if !known || need != len(args) {
		f.Usage()
		os.Exit(2)
	}
	at := func(what string) string { return "/volumes/" + url.PathEscape(args[0]) + "/" + what }
	switch command {
	case "list":
		var all []server.VolumeInfo
		if err := c.call(ctx, "GET", "/volumes", nil, &all); err != nil || c.json {
			return err
		}
		list(all)
	case "diff":
		var d []fs.Difference
		if err := c.call(ctx, "GET", at("diff"), url.Values{"branch": {args[1]}}, &d); err != nil || c.json {
			return err
		}
		differences(d)
	case "merge":
		var m store.Merged
		if err := c.call(ctx, "POST", at("merge"), url.Values{"branch": {args[1]}, "into": {args[2]}, "prefer": {prefer}}, &m); err != nil || c.json {
			return err
		}
		for _, x := range m.Conflicts {
			fmt.Printf("both\t%s: %s\n", x.Path, x.What)
		}
		if !m.Done {
			return errors.New("nothing was merged; --prefer-branch takes the branch's side in all of these")
		}
		differences(m.Changes)
		fmt.Printf("merged, version %d\n", m.Version)
	case "freeze":
		var b struct{ ID, At uint64 }
		if err := c.call(ctx, "POST", at("freeze"), url.Values{"of": {args[1]}, "name": {args[2]}}, &b); err != nil || c.json {
			return err
		}
		fmt.Printf("branch %d (%s) has version %d of %s; the volume is still\n", b.ID, args[2], b.At, args[1])
	case "thaw", "forget", "detach", "remove":
		form := url.Values{}
		if command != "thaw" {
			form.Set(map[string]string{"forget": "hold", "detach": "machine", "remove": "branch"}[command], args[1])
		}
		var none struct{}
		return c.call(ctx, "POST", at(command), form, &none)
	}
	return nil
}

func differences(d []fs.Difference) {
	for _, x := range d {
		path := x.Path
		if x.Dir {
			path += "/"
		}
		if x.From != "" {
			path += "\t(was " + x.From + ")"
		}
		fmt.Printf("%s\t%s\n", x.How, path)
	}
}

func size(n uint64) string {
	switch {
	case n >= 10<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 10<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	}
	return fmt.Sprintf("%.1f KiB", float64(n)/(1<<10))
}

func list(all []server.VolumeInfo) {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	for i, v := range all {
		if i > 0 {
			fmt.Fprintln(w)
		}
		fmt.Fprintf(w, "volume %s: %s of %s\n", v.Name, size(v.Used), size(v.Limit))
		fmt.Fprintln(w, "BRANCH\tNAME\tMADE FROM\tVERSION\tFILES\tSIZE\tMADE\tMACHINES")
		for _, b := range v.Branches {
			from := "-"
			if b.Of != 0 {
				from = fmt.Sprintf("%d at %d", b.Of, b.At)
			}
			name := b.Name
			if name == "" {
				name = "-"
			}
			fmt.Fprintf(w, "%d\t%s\t%s\t%d\t%d\t%s\t%s\t%s\n", b.ID, name, from, b.Version, b.Files, size(b.Bytes), b.Made.Format(time.DateTime), strings.Join(b.Machines, " "))
		}
		if len(v.Holds) > 0 {
			fmt.Fprintln(w, "KEPT\tFOR A POINT OF\tBRANCH\tVERSIONS\tFROM\tTO\tSINCE")
			for _, h := range v.Holds {
				fmt.Fprintf(w, "%d\t%s\t%d\t%d\t%d\t%d\t%s\n", h.ID, h.Machine, h.Branch, h.Versions, h.First, h.Last, h.At.Format(time.DateTime))
			}
		}
	}
	w.Flush()
}
