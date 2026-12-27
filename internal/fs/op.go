// Package fs is the folder itself: one version of it (State), the operations on it (Op) and what they answer (Reply).
//
// Apply is a function of its arguments alone. The server runs it once for each change, and again for each change in the
// log when it starts.
package fs

import (
	"encoding/binary"
	"errors"
	"math"
)

// Kind says what an Op does.
type Kind uint8

// The operations. Those up to lastRead change nothing.
const (
	Lookup Kind = iota + 1
	Getattr
	Readlink
	Readdir
	Read
	Getxattr
	Listxattr
	Statfs
	Getlk
	Seek
	lastRead

	Setattr
	Create
	Mknod
	Mkdir
	Symlink
	Link
	Unlink
	Rmdir
	Rename
	Write
	Fallocate
	CopyRange
	Setxattr
	Removexattr
	Open
	Close
	Setlk
	Unlock
	lastChange

	// Fsync is neither: it waits for what was changed before.
	Fsync
)

// Changes says whether the operation can change the folder.
func (k Kind) Changes() bool { return k > lastRead && k < lastChange }

// Known says whether there is such an operation.
func (k Kind) Known() bool {
	return k > 0 && k < lastRead || k.Changes() || k == Fsync
}

// The attributes that Setattr sets, in Op.Valid.
const (
	SetMode uint32 = 1 << iota
	SetUID
	SetGID
	SetSize
	SetAtime
	SetMtime
	SetAtimeNow
	SetMtimeNow
	// KillPriv, also for Write and Open: whoever does this may not leave setuid behind.
	KillPriv
)

// What Rename, Open, Write, Setlk and Fallocate can be asked in Op.Flags.
const (
	NoReplace uint32 = 1
	Exchange  uint32 = 2

	Truncate uint32 = 1

	// Append is for Write: at the end of the file, wherever that is by now, and not at Off.
	Append uint32 = 1

	Wait  uint32 = 1
	Flock uint32 = 2

	KeepSize  uint32 = 1
	PunchHole uint32 = 2
	ZeroRange uint32 = 16
)

// The types of lock.
const (
	ReadLock  uint32 = 0
	WriteLock uint32 = 1
	NoLock    uint32 = 2
)

// Op is one operation. Which fields mean something depends on its Kind.
type Op struct {
	Kind         Kind
	Ino, Ino2    uint64
	Name, Name2  string
	Mode, Rdev   uint32
	UID, GID     uint32
	Flags, Valid uint32
	Off, Off2    uint64
	Len          uint64
	Atime, Mtime int64
	Owner        uint64
	PID, Type    uint32
	Data         []byte
}

// ErrMalformed is what reading a message gives that is not one.
var ErrMalformed = errors.New("malformed message")

func (o *Op) numbers() [18]uint64 {
	return [18]uint64{o.Ino, o.Ino2, uint64(o.Mode), uint64(o.Rdev), uint64(o.UID), uint64(o.GID), uint64(o.Flags),
		uint64(o.Valid), o.Off, o.Off2, o.Len, uint64(o.Atime), uint64(o.Mtime), o.Owner, uint64(o.PID),
		uint64(o.Type), uint64(len(o.Name)), uint64(len(o.Name2))}
}

// Append writes the operation without its Data: its kind, which of its numbers are not zero, those, and its names.
func (o *Op) Append(b []byte) []byte {
	b = append(b, byte(o.Kind))
	n := o.numbers()
	var there uint32
	for i, v := range n {
		if v != 0 {
			there |= 1 << i
		}
	}
	b = binary.AppendUvarint(b, uint64(there))
	for _, v := range n {
		if v != 0 {
			b = binary.AppendUvarint(b, v)
		}
	}
	return append(append(b, o.Name...), o.Name2...)
}

// ReadOp reads what Append wrote, and answers what comes after it.
func ReadOp(b []byte) (*Op, []byte, error) {
	r := Reader{B: b}
	o := &Op{Kind: Kind(r.Byte())}
	there := r.Uvarint()
	var n [18]uint64
	for i := range n {
		if there&(1<<i) != 0 {
			n[i] = r.Uvarint()
		}
	}
	for _, i := range []int{2, 3, 4, 5, 6, 7, 14, 15} {
		if n[i] > math.MaxUint32 {
			return nil, nil, ErrMalformed
		}
	}
	o.Ino, o.Ino2, o.Mode, o.Rdev, o.UID, o.GID = n[0], n[1], uint32(n[2]), uint32(n[3]), uint32(n[4]), uint32(n[5])
	o.Flags, o.Valid, o.Off, o.Off2, o.Len = uint32(n[6]), uint32(n[7]), n[8], n[9], n[10]
	o.Atime, o.Mtime, o.Owner, o.PID, o.Type = int64(n[11]), int64(n[12]), n[13], uint32(n[14]), uint32(n[15])
	o.Name = string(r.Bytes(n[16]))
	o.Name2 = string(r.Bytes(n[17]))
	if r.Bad || there>>18 != 0 || !o.Kind.Known() {
		return nil, nil, ErrMalformed
	}
	return o, r.B, nil
}

// Reader reads numbers and bytes off the front of B. After something is missing, Bad is set and all it reads is zero.
type Reader struct {
	B   []byte
	Bad bool
}

// Byte reads one byte.
func (r *Reader) Byte() byte {
	if b := r.Bytes(1); len(b) == 1 {
		return b[0]
	}
	return 0
}

// Uvarint reads one number.
func (r *Reader) Uvarint() uint64 {
	v, n := binary.Uvarint(r.B)
	if n <= 0 || r.Bad {
		r.Bad = true
		return 0
	}
	r.B = r.B[n:]
	return v
}

// Varint reads one number that may be negative.
func (r *Reader) Varint() int64 {
	v := r.Uvarint()
	return int64(v>>1) ^ -int64(v&1)
}

// Bytes reads n bytes. They stay part of B.
func (r *Reader) Bytes(n uint64) []byte {
	if r.Bad || n > uint64(len(r.B)) {
		r.Bad = true
		return nil
	}
	b := r.B[:n:n]
	r.B = r.B[n:]
	return b
}

// String reads a length and as many bytes.
func (r *Reader) String() string { return string(r.Bytes(r.Uvarint())) }

// AppendString writes what Reader.String reads.
func AppendString(b []byte, s string) []byte {
	return append(binary.AppendUvarint(b, uint64(len(s))), s...)
}

// Attr is what stat says of an inode, and DataVer, which is another number each time the file's data was changed.
type Attr struct {
	Ino                 uint64
	Mode, Nlink         uint32
	UID, GID, Rdev      uint32
	Size, Blocks        uint64
	Atime, Mtime, Ctime int64
	DataVer             uint64
}

// Append writes the attributes.
func (a *Attr) Append(b []byte) []byte {
	for _, v := range [...]uint64{a.Ino, uint64(a.Mode), uint64(a.Nlink), uint64(a.UID), uint64(a.GID), uint64(a.Rdev),
		a.Size, a.Blocks, uint64(a.Atime), uint64(a.Mtime), uint64(a.Ctime), a.DataVer} {
		b = binary.AppendUvarint(b, v)
	}
	return b
}

// ReadAttr reads what Attr.Append wrote.
func ReadAttr(r *Reader) Attr {
	var n [12]uint64
	for i := range n {
		n[i] = r.Uvarint()
	}
	return Attr{n[0], uint32(n[1]), uint32(n[2]), uint32(n[3]), uint32(n[4]), uint32(n[5]), n[6], n[7],
		int64(n[8]), int64(n[9]), int64(n[10]), n[11]}
}

// Entry is one name in a directory.
type Entry struct {
	Name string
	Ino  uint64
	Type uint32 // as in Attr.Mode
}

// Reply is what an operation answers. Errno is 0 or what went wrong, and then the rest means nothing.
type Reply struct {
	Errno   int32
	Attr    *Attr  // of the inode it was about, or that it made
	N       uint64 // bytes written or copied, or a position
	Was     uint64 // the DataVer before a change of data
	Lock    *Lock  // for Getlk, one that is in the way
	Entries []Entry
	Data    []byte // what was read
}

// Append writes the reply without its Data.
func (p *Reply) Append(b []byte) []byte {
	b = binary.AppendUvarint(b, uint64(p.Errno))
	if p.Errno != 0 {
		return b
	}
	var there byte
	if p.Attr != nil {
		there |= 1
	}
	if p.N != 0 || p.Was != 0 {
		there |= 2
	}
	if p.Lock != nil {
		there |= 4
	}
	if p.Entries != nil {
		there |= 8
	}
	b = append(b, there)
	if p.Attr != nil {
		b = p.Attr.Append(b)
	}
	if there&2 != 0 {
		b = binary.AppendUvarint(binary.AppendUvarint(b, p.N), p.Was)
	}
	if p.Lock != nil {
		b = p.Lock.append(b)
	}
	if p.Entries != nil {
		b = binary.AppendUvarint(b, uint64(len(p.Entries)))
		for _, e := range p.Entries {
			b = binary.AppendUvarint(binary.AppendUvarint(AppendString(b, e.Name), e.Ino), uint64(e.Type))
		}
	}
	return b
}

// ReadReply reads what Reply.Append wrote. All that comes after it is the reply's Data.
func ReadReply(b []byte) (*Reply, error) {
	r := Reader{B: b}
	p := &Reply{Errno: int32(r.Uvarint())}
	if p.Errno == 0 {
		there := r.Byte()
		if there&1 != 0 {
			a := ReadAttr(&r)
			p.Attr = &a
		}
		if there&2 != 0 {
			p.N, p.Was = r.Uvarint(), r.Uvarint()
		}
		if there&4 != 0 {
			l := readLock(&r)
			p.Lock = &l
		}
		if there&8 != 0 {
			p.Entries = []Entry{}
			for n := r.Uvarint(); n > 0 && !r.Bad; n-- {
				p.Entries = append(p.Entries, Entry{r.String(), r.Uvarint(), uint32(r.Uvarint())})
			}
		}
	}
	if r.Bad {
		return nil, ErrMalformed
	}
	p.Data = r.B
	return p, nil
}
