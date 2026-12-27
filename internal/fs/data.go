package fs

import "syscall"

// uncover takes the extents of [from, to) from a file. from has to be a multiple of Block, and so has to, unless it is
// not before the file's end.
func uncover(n *Inode, from, to uint64) {
	if from >= to {
		return
	}
	if at, e, ok := n.Extents.Before(from); ok && at < from && at+uint64(e.Len) > from {
		n.Extents = n.Extents.Set(at, Extent{e.In, e.From, uint32(from - at)})
		if end := at + uint64(e.Len); end > to {
			n.Extents = n.Extents.Set(to, Extent{e.In, e.From + uint32(to-at), uint32(end - to)})
			return
		}
	}
	var gone []uint64
	var rest *Extent
	n.Extents.From(from, func(at uint64, e Extent) bool {
		if at >= to {
			return false
		}
		gone = append(gone, at)
		if end := at + uint64(e.Len); end > to {
			rest = &Extent{e.In, e.From + uint32(to-at), uint32(end - to)}
		}
		return true
	})
	for _, at := range gone {
		n.Extents = n.Extents.Delete(at)
	}
	if rest != nil {
		n.Extents = n.Extents.Set(to, *rest)
	}
}

func up(v uint64) uint64 { return (v + Block - 1) &^ (Block - 1) }

// recount sets how much of the disk an inode's extents are.
func (w *change) recount(n *Inode, was uint64) {
	w.Bytes += (n.Blocks - was) * 512
}

func blocks(e Extent) uint64 { return up(uint64(e.Len)) / 512 }

// replace puts extents in the place of [from, to), and keeps the count of blocks.
func (w *change) replace(n *Inode, from, to uint64, with func(set func(at uint64, e Extent))) {
	was := n.Blocks
	// Only extents that touch the range change, so only those are counted.
	n.Blocks -= covered(n, from, to)
	uncover(n, from, to)
	with(func(at uint64, e Extent) {
		if before, last, ok := n.Extents.Before(at); ok && before+uint64(last.Len) == at && last.In == e.In &&
			last.From+last.Len == e.From && last.Len%Block == 0 {
			// What is beside another in the file and in the data file is one extent with it.
			n.Extents = n.Extents.Set(before, Extent{last.In, last.From, last.Len + e.Len})
			return
		}
		n.Extents = n.Extents.Set(at, e)
	})
	n.Blocks += covered(n, from, to)
	w.recount(n, was)
}

// covered is how many blocks of 512 bytes the extents in [from, to) take. Both ends are taken as whole Blocks.
func covered(n *Inode, from, to uint64) uint64 {
	var sum uint64
	count := func(at uint64, e Extent) {
		start, end := max(at, from), min(at+up(uint64(e.Len)), up(to))
		if start < end {
			sum += (end - start) / 512
		}
	}
	if at, e, ok := n.Extents.Before(from); ok && at < from {
		count(at, e)
	}
	n.Extents.From(from, func(at uint64, e Extent) bool {
		if at >= up(to) {
			return false
		}
		count(at, e)
		return true
	})
	return sum
}

// write puts the data the caller has stored in w.Put into a file. Put begins at the Block that Off is in and ends where
// Off+Len is, or at the end of that Block when the file goes on there.
func (w *change) write(o *Op) *Reply {
	n := w.inode(o.Ino)
	switch {
	case n == nil:
		return fail(syscall.ENOENT)
	case n.Mode&TypeMask != File:
		return fail(syscall.EINVAL)
	}
	off := o.Off
	if off > MaxSize || o.Len > MaxSize-off {
		return fail(syscall.EFBIG)
	}
	was := n.DataVer
	n = edit(n)
	at := off &^ (Block - 1)
	end := at
	for _, e := range w.Put {
		end += uint64(e.Len)
	}
	w.replace(n, at, max(end, at), func(set func(uint64, Extent)) {
		for _, e := range w.Put {
			set(at, e)
			at += uint64(e.Len)
		}
	})
	n.Size = max(n.Size, off+o.Len)
	if o.Valid&KillPriv != 0 {
		killPriv(n)
	}
	n.Mtime, n.Ctime, n.DataVer = w.Now, w.Now, w.dataVer
	w.put(n)
	p := w.attr(n.Ino)
	p.N, p.Was = o.Len, was
	return p
}

// resize cuts a file off or makes it longer. What it cuts within a Block stays behind the extent's end and is never
// read again, because an extent knows its length.
func (w *change) resize(n *Inode, size uint64) syscall.Errno {
	switch {
	case n.Mode&TypeMask == Dir:
		return syscall.EISDIR
	case n.Mode&TypeMask != File:
		return syscall.EINVAL
	case size > MaxSize:
		return syscall.EFBIG
	}
	if size < n.Size {
		w.cut(n, size, n.Size)
	}
	n.Size, n.DataVer = size, w.dataVer
	return 0
}

// cut makes [from, to) of a file zeros, when to is its end or a multiple of Block. from can be anything.
func (w *change) cut(n *Inode, from, to uint64) {
	w.replace(n, up(from), up(to), func(func(uint64, Extent)) {})
	if from%Block == 0 {
		return
	}
	if at, e, ok := n.Extents.Before(from); ok && at+uint64(e.Len) > from {
		n.Extents = n.Extents.Set(at, Extent{e.In, e.From, uint32(from - at)})
	}
}

func (w *change) fallocate(o *Op) *Reply {
	n := w.inode(o.Ino)
	end := o.Off + o.Len
	switch {
	case n == nil:
		return fail(syscall.ENOENT)
	case n.Mode&TypeMask != File:
		return fail(notSupported)
	case o.Len == 0:
		return fail(syscall.EINVAL)
	case o.Off > MaxSize || o.Len > MaxSize-o.Off:
		return fail(syscall.EFBIG)
	case o.Flags&^(KeepSize|PunchHole|ZeroRange) != 0:
		return fail(notSupported)
	}
	was := n.DataVer
	n = edit(n)
	if o.Flags&(PunchHole|ZeroRange) != 0 && o.Off < n.Size {
		edges := Edges(n, o)
		to := end &^ (Block - 1)
		if end >= n.Size {
			to = up(n.Size)
		}
		if from := up(o.Off); from < to {
			w.cut(n, from, to)
		}
		for i, at := range edges {
			w.replace(n, at, at+uint64(w.Put[i].Len), func(set func(uint64, Extent)) { set(at, w.Put[i]) })
		}
	}
	if o.Flags&KeepSize == 0 {
		n.Size = max(n.Size, end)
	}
	n.Mtime, n.Ctime, n.DataVer = w.Now, w.Now, w.dataVer
	w.put(n)
	p := w.attr(n.Ino)
	p.Was = was
	return p
}

// Edges are where the Blocks begin of which a hole takes only a part. The caller of Apply stores them anew, up to the
// end of the file, with zeros where the hole is, and has them in Change.Put.
func Edges(n *Inode, o *Op) []uint64 {
	if o.Kind != Fallocate || o.Flags&(PunchHole|ZeroRange) == 0 || o.Len == 0 || o.Off >= n.Size || o.Len > MaxSize {
		return nil
	}
	var out []uint64
	end := o.Off + o.Len
	if o.Off%Block != 0 {
		out = append(out, o.Off&^(Block-1))
	}
	if tail := end &^ (Block - 1); end%Block != 0 && end < n.Size && (len(out) == 0 || out[0] != tail) {
		out = append(out, tail)
	}
	return out
}

// Zeroed fills the part of an edge that the hole takes. b is the file's from at on.
func (o *Op) Zeroed(at uint64, b []byte) {
	stop := at + uint64(len(b))
	clear(b[min(max(o.Off, at), stop)-at : min(o.Off+o.Len, stop)-at])
}

// copyRange gives a range of one file to another without copying it: both then have the same extents.
func (w *change) copyRange(o *Op) *Reply {
	a, b := w.inode(o.Ino), w.inode(o.Ino2)
	switch {
	case a == nil || b == nil:
		return fail(syscall.ENOENT)
	case a.Mode&TypeMask != File || b.Mode&TypeMask != File:
		return fail(syscall.EINVAL)
	}
	length := o.Len
	if o.Off >= a.Size {
		length = 0
	} else {
		length = min(length, a.Size-o.Off)
	}
	end := o.Off + length
	if length > 0 && (o.Off%Block != 0 || o.Off2%Block != 0 || o.Off2 > MaxSize-length ||
		length%Block != 0 && (end != a.Size || o.Off2+length < b.Size) ||
		o.Ino == o.Ino2 && o.Off < o.Off2+length && o.Off2 < end) {
		return fail(syscall.EXDEV) // the kernel then copies it by reading and writing
	}
	if length == 0 {
		p := w.attr(b.Ino)
		p.Was = b.DataVer
		return p
	}
	was := b.DataVer
	b = edit(b)
	w.replace(b, o.Off2, o.Off2+up(length), func(set func(uint64, Extent)) {
		give := func(at uint64, e Extent) {
			start, stop := max(at, o.Off), min(at+uint64(e.Len), end)
			if start < stop {
				set(start-o.Off+o.Off2, Extent{e.In, e.From + uint32(start-at), uint32(stop - start)})
			}
		}
		if at, e, ok := a.Extents.Before(o.Off); ok && at < o.Off {
			give(at, e)
		}
		a.Extents.From(o.Off, func(at uint64, e Extent) bool {
			if at >= end {
				return false
			}
			give(at, e)
			return true
		})
	})
	b.Size = max(b.Size, o.Off2+length)
	b.Mtime, b.Ctime, b.DataVer = w.Now, w.Now, w.dataVer
	w.put(b)
	p := w.attr(b.Ino)
	p.N, p.Was = length, was
	return p
}

// Pieces calls f for each piece of [off, off+length) that has data, in order. The rest is zeros.
func (n *Inode) Pieces(off, length uint64, f func(at uint64, e Extent) error) error {
	end := min(off+length, n.Size)
	var err error
	give := func(at uint64, e Extent) bool {
		if start, stop := max(at, off), min(at+uint64(e.Len), end); start < stop {
			err = f(start, Extent{e.In, e.From + uint32(start-at), uint32(stop - start)})
		}
		return err == nil
	}
	if at, e, ok := n.Extents.Before(off); ok && at < off && !give(at, e) {
		return err
	}
	n.Extents.From(off, func(at uint64, e Extent) bool { return at < end && give(at, e) })
	return err
}
