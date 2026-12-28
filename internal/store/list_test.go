package store

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// listAll goes through all pages and returns the names on them.
func listAll(t *testing.T, s *Store, prefix string, limit int) []string {
	t.Helper()
	var names []string
	after := ""
	for {
		page, err := s.List(prefix, after, limit)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Records) > limit || page.More && len(page.Records) == 0 {
			t.Fatalf("page of %d records with limit %d, more: %v", len(page.Records), limit, page.More)
		}
		for _, record := range page.Records {
			if record.Name <= after {
				t.Fatalf("got %q after %q", record.Name, after)
			}
			after = record.Name
			names = append(names, record.Name)
		}
		if !page.More {
			return names
		}
	}
}

func TestList(t *testing.T) {
	s, dir := openTemp(t)
	// In the order of their bytes, in which "-" and "." come before "/"
	names := []string{"A", "a", "a!", "a-b", "a.b", "a/b", "a/b/c", "a/b0", "a0", "b", "あ", "荷物/1", "荷物/10", "荷物/2", "\U0010ffff"}
	for _, i := range rand.Perm(len(names)) {
		mustPut(t, s, names[i], names[i])
	}
	mustPut(t, s, "a/deleted", "x")
	if err := s.Delete("a/deleted", Condition{}); err != nil {
		t.Fatal(err)
	}

	check := func(s *Store) {
		for _, prefix := range []string{"", "a", "a/", "a/b", "荷物/", "荷物/1", "\xe8", "z", "\U0010ffff", "\xff"} {
			var want []string
			for _, name := range names {
				if strings.HasPrefix(name, prefix) {
					want = append(want, name)
				}
			}
			for _, limit := range []int{1, 2, 3, 1000} {
				if got := listAll(t, s, prefix, limit); !slices.Equal(got, want) {
					t.Errorf("prefix %q, limit %d: got %q, want %q", prefix, limit, got, want)
				}
			}
		}
	}
	check(s)
	_ = s.Close()
	check(mustReopen(t, dir))
}

func TestListAfterAnyName(t *testing.T) {
	s, _ := openTemp(t)
	for _, name := range []string{"b/1", "b/3", "c"} {
		mustPut(t, s, name, name)
	}
	tests := []struct{ prefix, after, want string }{
		{"b/", "", "b/1 b/3"},
		{"b/", "a", "b/1 b/3"}, // Before the prefix
		{"b/", "b/2", "b/3"},   // Deleted in the meantime
		{"b/", "b/3", ""},      // The last one
		{"b/", "c", ""},        // Behind the prefix
		{"", "b/3", "c"},
	}
	for _, tt := range tests {
		page, err := s.List(tt.prefix, tt.after, 10)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, record := range page.Records {
			names = append(names, record.Name)
		}
		if got := strings.Join(names, " "); got != tt.want {
			t.Errorf("prefix %q after %q: got %q, want %q", tt.prefix, tt.after, got, tt.want)
		}
	}
}

func TestListWhileObjectsComeAndGo(t *testing.T) {
	s, _ := openTemp(t)
	var permanent []string
	for i := range 50 {
		name := fmt.Sprintf("%03d", i*10)
		permanent = append(permanent, name)
		mustPut(t, s, name, "x")
	}
	var deleted atomic.Int64
	var failed atomic.Bool
	var group sync.WaitGroup
	stop := make(chan struct{})
	for writer := range 4 {
		group.Go(func() {
			for i := writer; ; i = (i + 7) % 500 {
				select {
				case <-stop:
					return
				default:
				}
				name := fmt.Sprintf("%03d", i)
				_, _, err := s.Put(PutRequest{Name: name, Body: strings.NewReader("y")})
				if err == nil && i%10 != 0 { // Not one of the permanent objects
					err = s.Delete(name, Condition{})
					deleted.Add(1)
				}
				if err != nil {
					t.Errorf("failed to change %s: %v", name, err)
					failed.Store(true)
					return
				}
			}
		})
	}
	for deleted.Load() < 300 && !failed.Load() { // Listing alone is so fast that it would meet no change
		var got []string
		for _, name := range listAll(t, s, "", 3) {
			if strings.HasSuffix(name, "0") {
				got = append(got, name)
			}
		}
		if !slices.Equal(got, permanent) {
			t.Errorf("got %q", got)
			break
		}
	}
	close(stop)
	group.Wait()
}

func TestListTellsAboutUnreadableRecords(t *testing.T) {
	s, dir := openTemp(t)
	mustPut(t, s, "a", "x")
	mustPut(t, s, "b", "x")
	_ = s.Close()
	if err := os.WriteFile(s.layout.record("a"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	page, err := mustReopen(t, dir).List("", "", 10)
	if err != nil || len(page.Records) != 1 || page.Unreadable != 1 {
		t.Errorf("got %+v, %v", page, err)
	}
}

func syntheticIndex(size int) *index {
	records := make([]Record, size)
	for i := range records {
		records[i] = Record{Name: fmt.Sprintf("folder/%08d", i), Version: 1}
	}
	return newIndex(records, nil)
}

func BenchmarkListPage(b *testing.B) {
	for _, size := range []int{1_000, 100_000} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			idx := syntheticIndex(size)
			for b.Loop() {
				idx.list("folder/", fmt.Sprintf("folder/%08d", size/2), 100)
			}
		})
	}
}

func TestPageTimeDoesNotDependOnTheNumberOfObjects(t *testing.T) {
	const small, factor = 1_000, 100
	fastest := func(size int) time.Duration {
		s := &Store{index: syntheticIndex(size)}
		best := time.Hour
		for range 50 {
			start := time.Now()
			for range 10 {
				if page, err := s.List("folder/", fmt.Sprintf("folder/%08d", size/2), 100); err != nil || len(page.Records) != 100 {
					t.Fatalf("got %d records, %v", len(page.Records), err)
				}
			}
			best = min(best, time.Since(start))
		}
		return best
	}
	a, b := fastest(small), fastest(small*factor)
	if b > a*5 { // Usually they are the same. Looking at every name takes 14 times as long or more
		t.Errorf("a page takes %v with %d objects and %v with %d", a, small, b, small*factor)
	}
}
