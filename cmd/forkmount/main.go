// Command forkmount is a shared folder for virtax machines that forks when a machine is forked: the host service
// (serve), the guest service (guest) and what the operator uses (ctl).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"forkmount/internal/client"
	"forkmount/internal/fuse"
	"forkmount/internal/guest"
	"forkmount/internal/server"
)

const usage = `forkmount: a shared folder that forks with its machines

  forkmount serve --listen=ADDRESS --config=FILE --worker=SOCKET   the host service, as virtax starts it
  forkmount guest SOCKET                                           the guest service, as virtax starts it
  forkmount mount SERVER DIRECTORY                                 a mount without virtax's guest service
  forkmount ctl ...                                                see forkmount ctl help
`

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	switch args := os.Args[2:]; os.Args[1] {
	case "serve":
		err = serve(ctx, args)
	case "guest":
		// The mount must outlive what fills the memory of the machine.
		os.WriteFile("/proc/self/oom_score_adj", []byte("-1000"), 0)
		if len(args) == 0 {
			err = errors.New("virtax gives the socket as the last argument")
			break
		}
		err = guest.Serve(ctx, args[len(args)-1])
	case "mount":
		err = mount(ctx, args)
	case "ctl":
		err = ctl(ctx, args)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "forkmount:", err)
		os.Exit(1)
	}
}

// bootID names this start of the host. After another one, what had not reached the disk is gone.
func bootID() string {
	b, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// home is the directory for the volumes: the config's, or data, which virtax names from 0.1.26 on, or the config's own
// directory before that. From 0.1.25 on, a service can make no new file beside its config.
func home(config, given, data string) (string, error) {
	beside := filepath.Dir(config)
	switch {
	case given != "":
		return given, nil
	case data == "":
		return beside, nil
	}
	// After an upgrade of virtax the volumes are still where they were. They cannot be moved from here, and to start with
	// empty ones would look as if all was lost.
	if _, err := os.Stat(filepath.Join(beside, "seed")); err == nil {
		if _, err := os.Stat(filepath.Join(data, "seed")); errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("the volumes are in %s, from an older virtax: move seed and the volumes' directories to %s", beside, data)
		}
	}
	return data, nil
}

func serve(ctx context.Context, args []string) error {
	f := flag.NewFlagSet("serve", flag.ExitOnError)
	listen := f.String("listen", "", "the address of the service; with no port, the config's or 7411")
	path := f.String("config", "", "the config, as JSON")
	worker := f.String("worker", "", "the worker's socket")
	f.Parse(args)
	text, err := os.ReadFile(*path)
	if err != nil {
		return err
	}
	var config server.Config
	if err := json.Unmarshal(text, &config); err != nil {
		return fmt.Errorf("%s: %w", *path, err)
	}
	config.Fill()
	if len(config.Volumes) == 0 {
		return errors.New(`the config has no "volumes"`)
	}
	if config.Dir, err = home(*path, config.Dir, os.Getenv("VIRTAX_DATA")); err != nil {
		return err
	}
	if err := os.MkdirAll(config.Dir, 0o700); err != nil {
		return err
	}
	if err := server.Seed(config.Dir, config.Volumes); err != nil {
		return err
	}
	address := *listen
	if _, _, err := net.SplitHostPort(address); err != nil {
		address = net.JoinHostPort(strings.Trim(address, "[]"), fmt.Sprint(config.Port))
	}
	s, err := server.New(config, server.NewWorker(*worker), bootID())
	if err != nil {
		return err
	}
	l, err := net.Listen("tcp", address)
	if err != nil {
		return errors.Join(err, s.Close())
	}
	control, err := server.ListenControl(filepath.Join(config.Dir, "ctl.sock"))
	if err != nil {
		return errors.Join(err, s.Close())
	}
	context.AfterFunc(ctx, func() { l.Close(); control.Close() })
	go s.Control(control)
	go s.Idle(ctx)
	log.Printf("serving %d volumes on %s", len(config.Volumes), l.Addr())
	err = s.Serve(l)
	return errors.Join(err, s.Close())
}

func mount(ctx context.Context, args []string) error {
	if len(args) != 2 {
		return errors.New("mount needs the server's address and a directory")
	}
	c := client.New(guest.Dial(args[0]))
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	ended := make(chan error, 1)
	go func() { ended <- c.Run(ctx) }()
	if err := c.Ready(ctx); err != nil {
		return err
	}
	context.AfterFunc(ctx, func() { fuse.Unmount(args[1]) })
	err := fuse.Serve(c, args[1], func() { log.Printf("%s is mounted", args[1]) })
	c.Bye()
	return err
}
