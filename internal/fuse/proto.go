// Package fuse gives the kernel of a Linux machine a mount whose operations a client does. It speaks the kernel's
// protocol on /dev/fuse itself.
package fuse

import (
	"encoding/binary"

	"forkmount/internal/fs"
)

// The operations of the protocol, by their names in linux/fuse.h.
const (
	opLookup        = 1
	opForget        = 2
	opGetattr       = 3
	opSetattr       = 4
	opReadlink      = 5
	opSymlink       = 6
	opMknod         = 8
	opMkdir         = 9
	opUnlink        = 10
	opRmdir         = 11
	opRename        = 12
	opLink          = 13
	opOpen          = 14
	opRead          = 15
	opWrite         = 16
	opStatfs        = 17
	opRelease       = 18
	opFsync         = 20
	opSetxattr      = 21
	opGetxattr      = 22
	opListxattr     = 23
	opRemovexattr   = 24
	opFlush         = 25
	opInit          = 26
	opOpendir       = 27
	opReaddir       = 28
	opReleasedir    = 29
	opFsyncdir      = 30
	opGetlk         = 31
	opSetlk         = 32
	opSetlkw        = 33
	opCreate        = 35
	opInterrupt     = 36
	opDestroy       = 38
	opBatchForget   = 42
	opFallocate     = 43
	opRename2       = 45
	opLseek         = 46
	opCopyFileRange = 47
)

// What the two sides agree on when the mount begins.
const (
	asyncRead      = 1 << 0
	posixLocks     = 1 << 1
	atomicTrunc    = 1 << 3
	bigWrites      = 1 << 5
	flockLocks     = 1 << 10
	autoInvalData  = 1 << 12
	parallelDirops = 1 << 18
	maxPages       = 1 << 22
	killPrivV2     = 1 << 28
	initExt        = 1 << 30
	mapDirect      = 1 << 4 // of the second word of flags: files with directIO can be mapped into memory

	wanted = asyncRead | posixLocks | atomicTrunc | bigWrites | flockLocks | autoInvalData | parallelDirops | maxPages | killPrivV2 | initExt
)

// How the kernel is to treat an open file.
const (
	directIO  = 1 << 0
	keepCache = 1 << 1
)

const (
	headerIn  = 40
	headerOut = 16
	pageSize  = 4096
)

// header is what every request begins with.
type header struct {
	op          uint32
	unique, ino uint64
	uid, gid    uint32
	pid         uint32
}

func readHeader(b []byte) header {
	e := binary.LittleEndian
	return header{e.Uint32(b[4:]), e.Uint64(b[8:]), e.Uint64(b[16:]), e.Uint32(b[24:]), e.Uint32(b[28:]), e.Uint32(b[32:])}
}

// in reads the numbers of a request in their order. The kernel's requests are never too short.
type in struct{ b []byte }

func (i *in) u32() uint32 {
	v := binary.LittleEndian.Uint32(i.b)
	i.b = i.b[4:]
	return v
}

func (i *in) u64() uint64 {
	v := binary.LittleEndian.Uint64(i.b)
	i.b = i.b[8:]
	return v
}

func (i *in) skip(n int) { i.b = i.b[n:] }

func (i *in) str() string {
	for n, c := range i.b {
		if c == 0 {
			s := string(i.b[:n])
			i.b = i.b[n+1:]
			return s
		}
	}
	s := string(i.b)
	i.b = nil
	return s
}

// out writes an answer. The first bytes are kept for its header.
type out struct{ b []byte }

func newOut(size int) *out { return &out{make([]byte, headerOut, headerOut+size)} }

func (o *out) u16(vs ...uint16) *out {
	for _, v := range vs {
		o.b = binary.LittleEndian.AppendUint16(o.b, v)
	}
	return o
}

func (o *out) u32(vs ...uint32) *out {
	for _, v := range vs {
		o.b = binary.LittleEndian.AppendUint32(o.b, v)
	}
	return o
}

func (o *out) u64(vs ...uint64) *out {
	for _, v := range vs {
		o.b = binary.LittleEndian.AppendUint64(o.b, v)
	}
	return o
}

func (o *out) attr(a *fs.Attr) *out {
	s := func(t int64) uint64 { return uint64((t - mod(t)) / 1e9) }
	n := func(t int64) uint32 { return uint32(mod(t)) }
	return o.u64(a.Ino, a.Size, a.Blocks, s(a.Atime), s(a.Mtime), s(a.Ctime)).u32(n(a.Atime), n(a.Mtime), n(a.Ctime),
		a.Mode, a.Nlink, a.UID, a.GID, a.Rdev, pageSize, 0)
}

func mod(t int64) int64 { return ((t % 1e9) + 1e9) % 1e9 }

func nanos(sec uint64, nsec uint32) int64 { return int64(sec)*1e9 + int64(nsec) }

// entry is a name's inode. Neither the name nor the attributes are valid for any time: another machine can change them,
// so the kernel asks each time.
func (o *out) entry(a *fs.Attr) *out { return o.u64(a.Ino, 0, 0, 0).u32(0, 0).attr(a) }

// dirent writes one name of a directory, unless there is no room for it.
func (o *out) dirent(limit int, ino, next uint64, mode uint32, name string) bool {
	size := (24 + len(name) + 7) &^ 7
	if len(o.b)-headerOut+size > limit {
		return false
	}
	o.u64(ino, next).u32(uint32(len(name)), mode>>12)
	o.b = append(o.b, name...)
	for len(o.b)%8 != 0 {
		o.b = append(o.b, 0)
	}
	return true
}
