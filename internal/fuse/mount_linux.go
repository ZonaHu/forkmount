package fuse

import (
	"errors"
	"fmt"
	"os"
	"syscall"
	"unsafe"

	"forkmount/internal/client"
)

type file struct{ fd int }

func (f file) read(b []byte) (int, error) {
	n, err := syscall.Read(f.fd, b)
	if errors.Is(err, syscall.ENODEV) {
		return 0, errUnmounted
	}
	return n, err
}

func (f file) write(head, data []byte) error {
	if len(data) == 0 {
		_, err := syscall.Write(f.fd, head)
		return err
	}
	v := [2]syscall.Iovec{{Base: &head[0]}, {Base: &data[0]}}
	v[0].SetLen(len(head))
	v[1].SetLen(len(data))
	if _, _, e := syscall.Syscall(syscall.SYS_WRITEV, uintptr(f.fd), uintptr(unsafe.Pointer(&v)), 2); e != 0 {
		return e
	}
	return nil
}

// Serve mounts the client's folder at a directory, which it makes, and serves it until it is unmounted. ready is called
// once programs can use it.
func Serve(c *client.Client, dir string, ready func()) error {
	// What a server of this mount that died has left. Programs that were in it have to come in again.
	for syscall.Unmount(dir, syscall.MNT_DETACH) == nil {
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	fd, err := syscall.Open("/dev/fuse", syscall.O_RDWR|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("/dev/fuse: %w", err)
	}
	defer syscall.Close(fd)
	flags := uintptr(syscall.MS_NOSUID | syscall.MS_NODEV)
	if c.ReadOnly() {
		flags |= syscall.MS_RDONLY
	}
	options := fmt.Sprintf("fd=%d,rootmode=40000,user_id=0,group_id=0,default_permissions,allow_other", fd)
	if err := syscall.Mount("forkmount", dir, "fuse.forkmount", flags, options); err != nil {
		return fmt.Errorf("mount %s: %w", dir, err)
	}
	m := newMount(c, file{fd})
	served := make(chan error, 1)
	go func() { served <- m.serve() }()
	// This waits until the kernel and the mount have agreed on how they speak.
	var s syscall.Stat_t
	if err := syscall.Stat(dir, &s); err != nil {
		Unmount(dir)
		return fmt.Errorf("the mount at %s does not answer: %w", dir, err)
	}
	// Read further ahead than the 128 KiB of the kernel's own.
	minor := s.Dev&0xff | (s.Dev>>12)&^0xff
	os.WriteFile(fmt.Sprintf("/sys/class/bdi/0:%d/read_ahead_kb", minor), []byte("1024"), 0)
	ready()
	return <-served
}

// Unmount ends a mount. Programs that are in it still keep what they have open until they close it.
func Unmount(dir string) error { return syscall.Unmount(dir, syscall.MNT_DETACH) }
