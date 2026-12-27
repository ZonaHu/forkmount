package server

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"forkmount/internal/pmap"
)

// Seed gives the maps of this process the seed that is kept in the service's directory, and makes one the first time.
// It has to be called before New. Without it, whoever names files could name them so that a map becomes a list.
func Seed(dir string, volumes map[string]VolumeConfig) error {
	path := filepath.Join(dir, "seed")
	b, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		// The volumes were written down in the order that the seed gave. They cannot do with another.
		for name := range volumes {
			if _, err := os.Stat(filepath.Join(dir, name, "data")); err == nil {
				return fmt.Errorf("%s is gone, and volume %s needs it", path, name)
			}
		}
		b = make([]byte, 8)
		rand.Read(b)
		err = writeDown(dir, path, b)
	}
	if err != nil {
		return err
	}
	if len(b) != 8 {
		return fmt.Errorf("%s has %d bytes, not 8", path, len(b))
	}
	pmap.Seed = binary.LittleEndian.Uint64(b)
	return nil
}

// writeDown makes a file that is either there with all it should have, or not there, whenever the host stops.
func writeDown(dir, path string, b []byte) error {
	f, err := os.OpenFile(path+".new", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := os.Rename(path+".new", path); err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}
