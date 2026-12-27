package fs

import "syscall"

// The errors are Linux's, by number, wherever this is built: they go into the log and to guests, which are all Linux.
const (
	noAttribute  = syscall.Errno(1000 + iota) // ENODATA
	notSupported                              // EOPNOTSUPP
	noAddress                                 // ENXIO
)

var linux = map[syscall.Errno]int32{
	syscall.EPERM: 1, syscall.ENOENT: 2, syscall.EINTR: 4, syscall.EIO: 5, noAddress: 6, syscall.EAGAIN: 11, syscall.EEXIST: 17,
	syscall.EXDEV: 18, syscall.ENOTDIR: 20, syscall.EISDIR: 21, syscall.EINVAL: 22, syscall.EFBIG: 27,
	syscall.ENOSPC: 28, syscall.EMLINK: 31, syscall.ERANGE: 34, syscall.ENAMETOOLONG: 36, syscall.ENOLCK: 37,
	syscall.ENOSYS: 38, syscall.ENOTEMPTY: 39, noAttribute: 61, notSupported: 95, syscall.ESTALE: 116,
	syscall.EROFS: 30,
}

func number(e syscall.Errno) int32 {
	if n, ok := linux[e]; ok {
		return n
	}
	panic("fs: no Linux number for " + e.Error())
}

// Fail is the reply that says only what went wrong.
func Fail(e syscall.Errno) *Reply { return fail(e) }
