package pmap

import (
	"math/rand/v2"
	"slices"
	"testing"
)

func TestAgainstAMap(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	var m Map[uint64, int]
	model := map[uint64]int{}
	type version struct {
		m     Map[uint64, int]
		model map[uint64]int
	}
	var kept []version
	for i := range 20000 {
		k := r.Uint64N(500)
		if r.IntN(3) == 0 {
			m = m.Delete(k)
			delete(model, k)
		} else {
			m = m.Set(k, i+1)
			model[k] = i + 1
		}
		if r.IntN(200) == 0 {
			c := map[uint64]int{}
			for k, v := range model {
				c[k] = v
			}
			kept = append(kept, version{m, c})
		}
	}
	kept = append(kept, version{m, model})
	for _, v := range kept {
		check(t, v.m, v.model)
	}
	for range 200 {
		a, b := kept[r.IntN(len(kept))], kept[r.IntN(len(kept))]
		got := map[uint64][2]int{}
		var order []uint64
		Diff(a.m, b.m, func(k uint64, was, is int, had, has bool) {
			got[k] = [2]int{was, is}
			order = append(order, k)
		})
		if !slices.IsSorted(order) {
			t.Fatal("the differences are out of order")
		}
		for k := range uint64(500) {
			d, said := got[k]
			if differs := a.model[k] != b.model[k]; differs != said || said && d != [2]int{a.model[k], b.model[k]} {
				t.Fatalf("key %d: %d and %d, said %v %v", k, a.model[k], b.model[k], said, d)
			}
		}
	}
}

func check(t *testing.T, m Map[uint64, int], model map[uint64]int) {
	t.Helper()
	if m.Len() != len(model) {
		t.Fatalf("%d entries, not %d", m.Len(), len(model))
	}
	var last uint64
	m.All(func(k uint64, v int) bool {
		if model[k] != v || k < last {
			t.Fatalf("key %d is %d, not %d", k, v, model[k])
		}
		last = k
		return true
	})
	for k := range uint64(500) {
		v, ok := m.Get(k)
		w, has := model[k]
		if ok != has || v != w {
			t.Fatalf("Get(%d)", k)
		}
		var want uint64
		found := false
		for q := range model {
			if q <= k && (!found || q > want) {
				want, found = q, true
			}
		}
		if at, _, ok := m.Before(k); ok != found || at != want {
			t.Fatalf("Before(%d) = %d %v, not %d %v", k, at, ok, want, found)
		}
	}
}

func TestTheShapeDependsOnTheContentsAlone(t *testing.T) {
	names := []string{}
	for i := range 1000 {
		names = append(names, "file-"+string(rune('a'+i%26))+string(rune('a'+i/26%26))+string(rune('a'+i/676)))
	}
	build := func(seed uint64) Map[string, int] {
		var m Map[string, int]
		r := rand.New(rand.NewPCG(seed, 0))
		for _, i := range r.Perm(len(names)) {
			m = m.Set(names[i], i).Set("gone", i).Delete("gone")
		}
		return m
	}
	var same func(a, b *Node[string, int]) bool
	same = func(a, b *Node[string, int]) bool {
		return a == nil && b == nil || a != nil && b != nil && a.K == b.K && same(a.L, b.L) && same(a.R, b.R)
	}
	if !same(build(1).Root, build(2).Root) {
		t.Fatal("two orders of the same entries made two shapes")
	}
}
