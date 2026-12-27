package client

import "syscall"

// Errors by Linux's numbers, as replies have them.
const (
	errAgain       int32 = 11
	errStale             = syscall.ESTALE
	errInterrupted       = syscall.EINTR
)
