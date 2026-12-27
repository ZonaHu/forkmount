package fs

import (
	"cmp"
	"fmt"
	"slices"

	"forkmount/internal/pmap"
)

// Difference is one path that is not the same in two versions.
type Difference struct {
	Path string `json:"path"`
	// How is "added", "removed", "changed" (its data), "attributes" or "moved".
	How  string `json:"how"`
	From string `json:"from,omitempty"` // where it was, when it was moved
	Dir  bool   `json:"dir,omitempty"`
}

// names finds a path for each inode in want. A file with several names has the first that was found.
func names(s *State, want map[uint64]bool) map[uint64]string {
	out := map[uint64]string{}
	var walk func(path string, n *Inode)
	walk = func(path string, n *Inode) {
		if _, ok := out[n.Ino]; ok || len(out) == len(want) {
			return
		}
		if want[n.Ino] {
			out[n.Ino] = path
		}
		n.Entries.All(func(name string, e Dirent) bool {
			if want[e.Ino] || e.Type == Dir {
				walk(path+"/"+name, mustInode(s, e.Ino))
			}
			return true
		})
	}
	walk("", mustInode(s, Root))
	return out
}

func sameAttr(a, b *Inode) bool {
	return a.Mode == b.Mode && a.UID == b.UID && a.GID == b.GID && a.Rdev == b.Rdev && a.Xattrs.Root == b.Xattrs.Root
}

func sameData(a, b *Inode) bool { return a.Extents.Root == b.Extents.Root && a.Size == b.Size }

// Diff is what is not the same in two versions of which one was made from the other, by path. Comparing them takes
// the time of the changes. Finding the paths of what changed can take a walk through the directories.
func Diff(was, is *State) []Difference {
	touched := map[uint64]bool{}
	pmap.Diff(was.Inodes, is.Inodes, func(ino uint64, a, b *Inode, had, has bool) {
		if had && a.Nlink == 0 {
			had = false
		}
		if has && b.Nlink == 0 {
			has = false
		}
		if had != has || had && (a.Mode&TypeMask != Dir && !sameData(a, b) || !sameAttr(a, b) || a.Parent != b.Parent) {
			touched[ino] = true
		}
		// A changed directory says which names came and went, and so finds what was moved.
		pmap.Diff(entriesOf(a), entriesOf(b), func(_ string, x, y Dirent, had, has bool) {
			if had && x != y {
				touched[x.Ino] = true
			}
			if has && x != y {
				touched[y.Ino] = true
			}
		})
	})
	before, after := names(was, touched), names(is, touched)
	var out []Difference
	for ino := range touched {
		from, had := before[ino]
		to, has := after[ino]
		a, b := mustInode(was, ino), mustInode(is, ino)
		switch {
		case had && !has:
			out = append(out, Difference{Path: from, How: "removed", Dir: a.Mode&TypeMask == Dir})
		case !had && has:
			out = append(out, Difference{Path: to, How: "added", Dir: b.Mode&TypeMask == Dir})
		case had && has:
			d := Difference{Path: to, Dir: b.Mode&TypeMask == Dir}
			if from != to {
				d.How, d.From = "moved", from
				out = append(out, d)
				d.From = ""
			}
			if !d.Dir && !sameData(a, b) {
				d.How = "changed"
				out = append(out, d)
			} else if !sameAttr(a, b) {
				d.How = "attributes"
				out = append(out, d)
			}
		}
	}
	slices.SortFunc(out, func(a, b Difference) int { return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.How, b.How)) })
	return out
}

func entriesOf(n *Inode) pmap.Map[string, Dirent] {
	if n == nil {
		return pmap.Map[string, Dirent]{}
	}
	return n.Entries
}

// Conflict is something that both sides of a merge changed, each in its own way.
type Conflict struct {
	Path string `json:"path"`
	What string `json:"what"`
}

// Merge brings into ours all that theirs changed since base, a version that both were made from. What both changed is a
// conflict, and theirs is taken when prefer is set. With conflicts and without prefer the state it answers is nil.
//
// An inode has the same number in all branches, so a file is recognised wherever it was moved.
func Merge(base, ours, theirs *State, prefer bool, now int64, dataVer uint64) (*State, []Conflict) {
	m := &merger{base: base, ours: ours, theirs: theirs, prefer: prefer, now: now, dataVer: dataVer}
	m.State = *ours
	type pair struct{ was, is *Inode }
	changed := map[uint64]pair{}
	var order []uint64
	pmap.Diff(base.Inodes, theirs.Inodes, func(ino uint64, a, b *Inode, _, _ bool) {
		if b != nil && b.Nlink == 0 {
			b = nil
		}
		if a != nil && a.Nlink == 0 {
			a = nil
		}
		if a == nil && b == nil {
			return
		}
		changed[ino] = pair{a, b}
		order = append(order, ino)
	})
	// What is new first, so that names can lead to it.
	for _, ino := range order {
		if p := changed[ino]; p.was == nil {
			m.bring(p.is)
		}
	}
	for _, ino := range order {
		if p := changed[ino]; p.was != nil && p.is != nil {
			m.contents(p.was, p.is)
		}
	}
	for _, ino := range order {
		p := changed[ino]
		if p.is != nil && p.is.Mode&TypeMask == Dir {
			m.entries(ino, entriesOf(p.was), p.is.Entries)
		}
	}
	m.settle()
	slices.SortFunc(m.conflicts, func(a, b Conflict) int { return cmp.Or(cmp.Compare(a.Path, b.Path), cmp.Compare(a.What, b.What)) })
	if len(m.conflicts) > 0 && !prefer {
		return nil, m.conflicts
	}
	m.Version++
	return &m.State, m.conflicts
}

type merger struct {
	State
	base, ours, theirs *State
	prefer             bool
	now                int64
	dataVer            uint64
	conflicts          []Conflict
}

// bring puts an inode of theirs into ours, where nobody has it open and no name leads to it yet.
func (m *merger) bring(is *Inode) {
	n := edit(is)
	n.Opens, n.Locks, n.Entries, n.Nlink, n.DataVer = 0, nil, pmap.Map[string, Dirent]{}, 0, m.dataVer
	if have := mustInode(&m.State, n.Ino); have != nil {
		n.Opens, n.Locks = have.Opens, have.Locks
		m.Bytes -= have.Blocks * 512
	}
	if n.Mode&TypeMask == Dir {
		n.Nlink = 2
	}
	m.Bytes += n.Blocks * 512
	m.Inodes = m.Inodes.Set(n.Ino, n)
}

func (m *merger) conflict(ino uint64, name, what string) bool {
	path := names(m.theirs, map[uint64]bool{ino: true})[ino]
	if path == "" {
		path = names(m.base, map[uint64]bool{ino: true})[ino]
	}
	if name != "" {
		path += "/" + name
	}
	m.conflicts = append(m.conflicts, Conflict{path, what})
	return m.prefer
}

// contents merges the data and the attributes of an inode that both have had.
func (m *merger) contents(was, is *Inode) {
	have := mustInode(&m.State, was.Ino)
	data := was.Mode&TypeMask != Dir && !sameData(was, is)
	attr := !sameAttr(was, is)
	if !data && !attr {
		return
	}
	if have == nil || have.Nlink == 0 {
		// Ours has removed it. If theirs still has a name for it, that is a conflict of the name as well.
		m.conflict(was.Ino, "", "changed in the branch and removed here")
		if !m.prefer {
			return
		}
		m.bring(is)
		return
	}
	n := edit(have)
	if data && (sameData(was, have) || !sameData(is, have) && m.conflict(was.Ino, "", "its data was changed on both sides")) {
		m.Bytes += (is.Blocks - n.Blocks) * 512
		n.Extents, n.Size, n.Blocks, n.Mtime, n.DataVer = is.Extents, is.Size, is.Blocks, is.Mtime, m.dataVer
	}
	if attr && (sameAttr(was, have) || !sameAttr(is, have) && m.conflict(was.Ino, "", "its attributes were changed on both sides")) {
		n.Mode, n.UID, n.GID, n.Xattrs = is.Mode, is.UID, is.GID, is.Xattrs
	}
	n.Ctime = m.now
	m.Inodes = m.Inodes.Set(n.Ino, n)
}

// entries merges the names in a directory.
func (m *merger) entries(ino uint64, was, is pmap.Map[string, Dirent]) {
	dir := mustInode(&m.State, ino)
	if dir == nil || dir.Nlink == 0 {
		if was.Root != is.Root {
			m.conflict(ino, "", "names were changed in the branch in a directory that was removed here")
		}
		return
	}
	d := edit(dir)
	pmap.Diff(was, is, func(name string, a, b Dirent, had, has bool) {
		now, there := d.Entries.Get(name)
		if there == has && (!has || now == b) {
			return // both sides did the same
		}
		if there != had || had && now != a {
			if !m.conflict(ino, name, "the name was changed on both sides") {
				return
			}
		}
		if has {
			d.Entries = d.Entries.Set(name, b)
		} else {
			d.Entries = d.Entries.Delete(name)
		}
		d.Mtime, d.Ctime = m.now, m.now
	})
	m.Inodes = m.Inodes.Set(ino, d)
}

// settle makes the link counts, the parents and the inodes agree with the names there are after a merge.
func (m *merger) settle() {
	links := map[uint64]uint32{}
	parent := map[uint64]uint64{Root: Root}
	var walk func(n *Inode)
	walk = func(n *Inode) {
		links[n.Ino] += 2
		var lost []string
		n.Entries.All(func(name string, e Dirent) bool {
			c := mustInode(&m.State, e.Ino)
			switch {
			case c == nil:
				lost = append(lost, name)
			case e.Type != Dir:
				links[e.Ino]++
			case parent[e.Ino] != 0:
				// Each side moved it to another place, so it would be in both.
				lost = append(lost, name)
			default:
				links[n.Ino]++
				parent[e.Ino] = n.Ino
				walk(c)
			}
			return true
		})
		if len(lost) > 0 {
			d := edit(mustInode(&m.State, n.Ino))
			for _, name := range lost {
				m.conflicts = append(m.conflicts, Conflict{fmt.Sprintf("(directory %d)/%s", n.Ino, name), "what it leads to was removed or moved here"})
				d.Entries = d.Entries.Delete(name)
			}
			m.Inodes = m.Inodes.Set(d.Ino, d)
		}
	}
	walk(mustInode(&m.State, Root))
	var fix []*Inode
	m.Inodes.All(func(ino uint64, n *Inode) bool {
		if n.Nlink != links[ino] || n.Mode&TypeMask == Dir && links[ino] > 0 && n.Parent != parent[ino] || n.Nlink == 0 && n.Opens == 0 {
			fix = append(fix, n)
		}
		return true
	})
	lost := map[uint64]bool{}
	for _, n := range fix {
		if had := mustInode(m.ours, n.Ino); links[n.Ino] == 0 && had != nil && had.Nlink > 0 {
			if was := mustInode(m.base, n.Ino); was == nil || !sameData(was, had) || !sameAttr(was, had) {
				lost[n.Ino] = true
			}
		}
	}
	for _, path := range names(m.ours, lost) {
		m.conflicts = append(m.conflicts, Conflict{path, "changed here and removed in the branch"})
	}
	for _, n := range fix {
		n = edit(n)
		n.Nlink = links[n.Ino]
		if n.Mode&TypeMask == Dir {
			n.Parent = parent[n.Ino]
			if n.Nlink == 0 {
				// Its place is gone, and with it the way to what is in it.
				n.Entries = pmap.Map[string, Dirent]{}
			}
		}
		if n.Nlink == 0 && n.Opens == 0 {
			m.Bytes -= n.Blocks * 512
			m.Inodes = m.Inodes.Delete(n.Ino)
			continue
		}
		m.Inodes = m.Inodes.Set(n.Ino, n)
	}
}
