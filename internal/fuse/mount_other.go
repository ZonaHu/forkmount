//go:build !linux

package fuse

import (
	"errors"

	"forkmount/internal/client"
)

var errLinux = errors.New("only Linux can mount this")

// Serve is for Linux.
func Serve(*client.Client, string, func()) error { return errLinux }

// Unmount is for Linux.
func Unmount(string) error { return errLinux }
