package store

import (
	"encoding/binary"
	"hash/crc32"

	"forkmount/internal/fs"
)

var castagnoli = crc32.MakeTable(crc32.Castagnoli)

// The kinds of record in a log. Each is one step of a volume, and reading the log takes the same steps again.
const (
	recChange = iota + 1
	recBranch
	recAttach
	recDetach
	recHold
	recKeep
	recForget
	recRemove
	recMark
	recEpoch
	recMerge
)

// put is one piece of the data that came with a change, and where it is.
type put struct {
	at  region
	len uint32
	sum uint32
}

// record is any of them. Which fields mean something depends on its kind.
type record struct {
	kind              byte
	branch, version   uint64
	other             uint64 // another branch, or a hold
	session, session2 string
	name, machine     string
	request, done     uint64
	now               int64
	all               bool
	list              []uint64
	puts              []put
	op                *fs.Op
}

const headerLen = 8

// frame writes a record with its length and checksum before it.
func (r *record) frame() []byte {
	b := make([]byte, headerLen, 128)
	b = append(b, r.kind)
	all := uint64(0)
	if r.all {
		all = 1
	}
	for _, v := range [...]uint64{r.branch, r.version, r.other, r.request, r.done, uint64(r.now), all} {
		b = binary.AppendUvarint(b, v)
	}
	for _, s := range [...]string{r.session, r.session2, r.name, r.machine} {
		b = fs.AppendString(b, s)
	}
	b = binary.AppendUvarint(b, uint64(len(r.list)))
	for _, v := range r.list {
		b = binary.AppendUvarint(b, v)
	}
	b = binary.AppendUvarint(b, uint64(len(r.puts)))
	for _, p := range r.puts {
		for _, v := range [...]uint64{p.at.off, uint64(p.at.len), uint64(p.len), uint64(p.sum)} {
			b = binary.AppendUvarint(b, v)
		}
	}
	if r.op != nil {
		b = r.op.Append(b)
	}
	binary.LittleEndian.PutUint32(b, uint32(len(b)-headerLen))
	binary.LittleEndian.PutUint32(b[4:], crc32.Checksum(b[headerLen:], castagnoli))
	return b
}

// next reads the first record of b and answers its length, or false when there is none that is whole.
func next(b []byte) (*record, int, bool) {
	if len(b) < headerLen {
		return nil, 0, false
	}
	n := int(binary.LittleEndian.Uint32(b))
	if n == 0 || n > len(b)-headerLen {
		return nil, 0, false
	}
	body := b[headerLen : headerLen+n]
	if crc32.Checksum(body, castagnoli) != binary.LittleEndian.Uint32(b[4:]) {
		return nil, 0, false
	}
	in := fs.Reader{B: body}
	r := &record{kind: in.Byte()}
	r.branch, r.version, r.other = in.Uvarint(), in.Uvarint(), in.Uvarint()
	r.request, r.done, r.now, r.all = in.Uvarint(), in.Uvarint(), int64(in.Uvarint()), in.Uvarint() == 1
	r.session, r.session2, r.name, r.machine = in.String(), in.String(), in.String(), in.String()
	for i := in.Uvarint(); i > 0 && !in.Bad; i-- {
		r.list = append(r.list, in.Uvarint())
	}
	for i := in.Uvarint(); i > 0 && !in.Bad; i-- {
		r.puts = append(r.puts, put{region{in.Uvarint(), uint32(in.Uvarint())}, uint32(in.Uvarint()), uint32(in.Uvarint())})
	}
	if r.kind == recChange && !in.Bad {
		op, _, err := fs.ReadOp(in.B)
		if err != nil {
			return nil, 0, false
		}
		r.op = op
	}
	return r, headerLen + n, !in.Bad
}
