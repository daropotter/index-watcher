package snowflake

import (
	"sort"
	"sync"
	"testing"
	"time"
)

func TestNewRejectsBadNode(t *testing.T) {
	for _, n := range []int{-1, 1024} {
		if _, err := New(n); err == nil {
			t.Errorf("New(%d) accepted", n)
		}
	}
}

func TestFieldsAndFormat(t *testing.T) {
	g, err := New(77)
	if err != nil {
		t.Fatal(err)
	}
	at := Epoch.Add(1234567 * time.Millisecond)
	g.now = func() time.Time { return at }
	id := g.Next()
	if Node(id) != 77 || !Time(id).Equal(at) {
		t.Fatalf("id %d: node %d time %v", id, Node(id), Time(id))
	}
	s := Format(id)
	if len(s) != Width {
		t.Fatalf("Format width %d: %q", len(s), s)
	}
	back, err := Parse(s)
	if err != nil || back != id {
		t.Fatalf("Parse(%q) = %d, %v", s, back, err)
	}
	if _, err := Parse("-5"); err == nil {
		t.Fatal("negative id accepted")
	}
	if _, err := Parse("x"); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestMonotonicWithClockSkewAndBursts(t *testing.T) {
	g, _ := New(1)
	cur := Epoch.Add(time.Hour)
	g.now = func() time.Time { return cur }
	var prev int64 = -1
	for i := 0; i < 3*(maxSeq+1); i++ { // exhausts the sequence within one ms
		if i == 5000 {
			cur = cur.Add(-time.Minute) // wall clock goes backwards
		}
		id := g.Next()
		if id <= prev {
			t.Fatalf("id %d not greater than %d at %d", id, prev, i)
		}
		if Format(id) <= Format(prev) && prev >= 0 {
			t.Fatalf("lexical order broken at %d", i)
		}
		prev = id
	}
}

func TestConcurrentUnique(t *testing.T) {
	g, _ := New(3)
	const workers, per = 8, 5000
	ids := make([]int64, 0, workers*per)
	var mu sync.Mutex
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			local := make([]int64, per)
			for i := range local {
				local[i] = g.Next()
			}
			mu.Lock()
			ids = append(ids, local...)
			mu.Unlock()
		}()
	}
	wg.Wait()
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	for i := 1; i < len(ids); i++ {
		if ids[i] == ids[i-1] {
			t.Fatalf("duplicate id %d", ids[i])
		}
	}
}
