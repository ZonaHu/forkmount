package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHome(t *testing.T) {
	service := t.TempDir()
	config := filepath.Join(service, "config.json")
	data := filepath.Join(service, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ what, given, data, want string }{
		{"virtax before 0.1.26 names no directory", "", "", service},
		{"virtax from 0.1.26 names one", "", data, data},
		{"the config's own comes first", "/elsewhere", data, "/elsewhere"},
	} {
		if got, err := home(config, c.given, c.data); err != nil || got != c.want {
			t.Errorf("%s: %q, %v, and not %q", c.what, got, err, c.want)
		}
	}

	// The folders that an older virtax had kept beside the config must not seem to be gone.
	if err := os.WriteFile(filepath.Join(service, "seed"), make([]byte, 8), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := home(config, "", data); err == nil {
		t.Errorf("it starts with nothing in %s, and the folders are in %s", got, service)
	} else if !strings.Contains(err.Error(), service) || !strings.Contains(err.Error(), data) {
		t.Errorf("%v: it does not say from where to where", err)
	}
	// Once they are moved, or begun anew, it goes on.
	if err := os.WriteFile(filepath.Join(data, "seed"), make([]byte, 8), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := home(config, "", data); err != nil || got != data {
		t.Errorf("%q, %v, and not %q", got, err, data)
	}
}

func TestControlSocket(t *testing.T) {
	service := t.TempDir()
	old, now := filepath.Join(service, "ctl.sock"), filepath.Join(service, "data", "ctl.sock")
	if err := os.Mkdir(filepath.Dir(now), 0o700); err != nil {
		t.Fatal(err)
	}
	if got := controlSocket(service); got != old {
		t.Errorf("with a volume named data: %s", got)
	}
	if err := os.WriteFile(now, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := controlSocket(service); got != now {
		t.Errorf("with the socket in the data directory: %s", got)
	}
}
