// Package pmap is an ordered map that never changes: setting a key makes a new map that shares all but O(log n)
// nodes with the old one.
//
// It is a treap whose priorities come from the keys. So a map's shape depends on its contents alone, and Diff can
// skip every part that two versions share.
package pmap

import (
	"cmp"
	"math/bits"
)

// Key is what a map can be ordered by.
type Key interface{ uint64 | string }

// Seed goes into every key's priority, so that nobody who chooses the keys can choose the shape of a map. It has to
// be set before the first map is made, and to stay the same for as long as maps are kept.
var Seed uint64 = 0x9e3779b97f4a7c15

// Node is one entry. It is exported for package store, which writes maps down with what they share.
type Node[K Key, V comparable] struct {
	K    K
	V    V
	L, R *Node[K, V]
	prio uint64
	size int
}

// Map is a map. The zero Map is empty.
type Map[K Key, V comparable] struct{ Root *Node[K, V] }

func mix(h uint64) uint64 {
	hi, lo := bits.Mul64(h^0xa0761d6478bd642f, 0xe7037ed1a0b428db)
	return hi ^ lo
}

func priority[K Key](k K) uint64 {
	switch k := any(k).(type) {
	case uint64:
		return mix(mix(k ^ Seed))
	case string:
		return ofString(k)
	}
	panic("pmap: a key is a uint64 or a string")
}

func ofString(s string) uint64 {
	h := Seed ^ uint64(len(s))
	for len(s) >= 8 {
		h = mix(h ^ (uint64(s[0]) | uint64(s[1])<<8 | uint64(s[2])<<16 | uint64(s[3])<<24 |
			uint64(s[4])<<32 | uint64(s[5])<<40 | uint64(s[6])<<48 | uint64(s[7])<<56))
		s = s[8:]
	}
	var last uint64
	for i := 0; i < len(s); i++ {
		last |= uint64(s[i]) << (8 * i)
	}
	return mix(mix(h ^ last))
}

func size[K Key, V comparable](n *Node[K, V]) int {
	if n == nil {
		return 0
	}
	return n.size
}

// Make is the node of an entry above two maps it lies between. Package store uses it to build a map it has read.
func Make[K Key, V comparable](k K, v V, l, r *Node[K, V]) *Node[K, V] {
	return &Node[K, V]{K: k, V: v, L: l, R: r, prio: priority(k), size: size(l) + size(r) + 1}
}

func (n *Node[K, V]) with(l, r *Node[K, V]) *Node[K, V] {
	if n.L == l && n.R == r {
		return n
	}
	return &Node[K, V]{K: n.K, V: n.V, L: l, R: r, prio: n.prio, size: size(l) + size(r) + 1}
}

// above says whether the entry with this priority and key belongs above n.
func above[K Key, V comparable](prio uint64, k K, n *Node[K, V]) bool {
	return prio > n.prio || prio == n.prio && k < n.K
}

// Len is the number of entries.
func (m Map[K, V]) Len() int { return size(m.Root) }

// Get finds a key's value.
func (m Map[K, V]) Get(k K) (V, bool) {
	for n := m.Root; n != nil; {
		switch cmp.Compare(k, n.K) {
		case 0:
			return n.V, true
		case -1:
			n = n.L
		default:
			n = n.R
		}
	}
	var none V
	return none, false
}

// Set is the map with k set to v.
func (m Map[K, V]) Set(k K, v V) Map[K, V] {
	return Map[K, V]{set(m.Root, k, v, priority(k))}
}

func set[K Key, V comparable](n *Node[K, V], k K, v V, prio uint64) *Node[K, V] {
	if n == nil {
		return &Node[K, V]{K: k, V: v, prio: prio, size: 1}
	}
	if k == n.K {
		if v == n.V {
			return n
		}
		return &Node[K, V]{K: k, V: v, L: n.L, R: n.R, prio: prio, size: n.size}
	}
	if above(prio, k, n) {
		l, r := split(n, k)
		return &Node[K, V]{K: k, V: v, L: l, R: r, prio: prio, size: n.size + 1}
	}
	if k < n.K {
		return n.with(set(n.L, k, v, prio), n.R)
	}
	return n.with(n.L, set(n.R, k, v, prio))
}

// split is the part of n before k and the part after it. An entry for k itself is left out.
func split[K Key, V comparable](n *Node[K, V], k K) (l, r *Node[K, V]) {
	switch {
	case n == nil:
		return nil, nil
	case n.K == k:
		return n.L, n.R
	case n.K < k:
		l, r = split(n.R, k)
		return n.with(n.L, l), r
	}
	l, r = split(n.L, k)
	return l, n.with(r, n.R)
}

// Delete is the map without k.
func (m Map[K, V]) Delete(k K) Map[K, V] { return Map[K, V]{del(m.Root, k)} }

func del[K Key, V comparable](n *Node[K, V], k K) *Node[K, V] {
	switch {
	case n == nil:
		return nil
	case k < n.K:
		return n.with(del(n.L, k), n.R)
	case k > n.K:
		return n.with(n.L, del(n.R, k))
	}
	return join(n.L, n.R)
}

func join[K Key, V comparable](l, r *Node[K, V]) *Node[K, V] {
	switch {
	case l == nil:
		return r
	case r == nil:
		return l
	case above(l.prio, l.K, r):
		return l.with(l.L, join(l.R, r))
	}
	return r.with(join(l, r.L), r.R)
}

// From calls f for each entry from k on, in order, until f says false.
func (m Map[K, V]) From(k K, f func(K, V) bool) { from(m.Root, k, f) }

func from[K Key, V comparable](n *Node[K, V], k K, f func(K, V) bool) bool {
	if n == nil {
		return true
	}
	if n.K < k {
		return from(n.R, k, f)
	}
	return from(n.L, k, f) && f(n.K, n.V) && all(n.R, f)
}

// All calls f for each entry, in order, until f says false.
func (m Map[K, V]) All(f func(K, V) bool) { all(m.Root, f) }

func all[K Key, V comparable](n *Node[K, V], f func(K, V) bool) bool {
	return n == nil || all(n.L, f) && f(n.K, n.V) && all(n.R, f)
}

// Before is the last entry whose key is not after k.
func (m Map[K, V]) Before(k K) (key K, v V, ok bool) {
	for n := m.Root; n != nil; {
		if n.K <= k {
			key, v, ok = n.K, n.V, true
			n = n.R
		} else {
			n = n.L
		}
	}
	return
}

// Diff calls f for each key whose value is not the same in a and b, in order. It takes the time of the differences and
// not of the maps, when one was made from the other.
func Diff[K Key, V comparable](a, b Map[K, V], f func(k K, was, is V, had, has bool)) {
	diff(a.Root, b.Root, f)
}

func diff[K Key, V comparable](a, b *Node[K, V], f func(K, V, V, bool, bool)) {
	var none V
	switch {
	case a == b:
	case a == nil:
		all(b, func(k K, v V) bool { f(k, none, v, false, true); return true })
	case b == nil:
		all(a, func(k K, v V) bool { f(k, v, none, true, false); return true })
	case a.K == b.K:
		diff(a.L, b.L, f)
		if a.V != b.V {
			f(a.K, a.V, b.V, true, true)
		}
		diff(a.R, b.R, f)
	case above(a.prio, a.K, b):
		// b would have a's key at its top if it had it at all.
		l, r := split(b, a.K)
		diff(a.L, l, f)
		f(a.K, a.V, none, true, false)
		diff(a.R, r, f)
	default:
		l, r := split(a, b.K)
		diff(l, b.L, f)
		f(b.K, none, b.V, false, true)
		diff(r, b.R, f)
	}
}
