package cache

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestHitMissAndExpiry(t *testing.T) {
	c := New[string](time.Minute, 10)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }

	var calls atomic.Int32
	load := func(context.Context) (string, error) {
		calls.Add(1)
		return "value", nil
	}

	v, hit, err := c.GetOrLoad(context.Background(), "k", load)
	if err != nil || hit || v != "value" {
		t.Fatalf("first call = (%q, %v, %v)", v, hit, err)
	}
	v, hit, err = c.GetOrLoad(context.Background(), "k", load)
	if err != nil || !hit || v != "value" {
		t.Fatalf("second call = (%q, %v, %v)", v, hit, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("load calls = %d, want 1", calls.Load())
	}

	now = now.Add(time.Minute)
	if _, hit, _ := c.GetOrLoad(context.Background(), "k", load); hit {
		t.Fatal("entry should be expired")
	}
	if calls.Load() != 2 {
		t.Fatalf("load calls after expiry = %d, want 2", calls.Load())
	}
}

func TestErrorsAreNotCached(t *testing.T) {
	c := New[string](time.Minute, 10)
	var calls atomic.Int32
	wantErr := errors.New("boom")
	load := func(context.Context) (string, error) {
		calls.Add(1)
		return "", wantErr
	}
	for i := 0; i < 2; i++ {
		if _, _, err := c.GetOrLoad(context.Background(), "k", load); !errors.Is(err, wantErr) {
			t.Fatalf("err = %v, want %v", err, wantErr)
		}
	}
	if calls.Load() != 2 {
		t.Fatalf("load calls = %d, want 2", calls.Load())
	}
}

func TestSingleflight(t *testing.T) {
	c := New[string](time.Minute, 10)
	started := make(chan struct{})
	release := make(chan struct{})
	var calls atomic.Int32

	load := func(context.Context) (string, error) {
		if calls.Add(1) == 1 {
			close(started)
		}
		<-release
		return "shared", nil
	}

	const n = 8
	var wg sync.WaitGroup
	results := make([]string, n)
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i], _, errs[i] = c.GetOrLoad(context.Background(), "k", load)
		}(i)
	}
	<-started
	close(release)
	wg.Wait()

	for i := 0; i < n; i++ {
		if errs[i] != nil || results[i] != "shared" {
			t.Fatalf("goroutine %d = (%q, %v)", i, results[i], errs[i])
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("load calls = %d, want 1", calls.Load())
	}
}

func TestWaiterHonorsContext(t *testing.T) {
	c := New[string](time.Minute, 10)
	started := make(chan struct{})
	release := make(chan struct{})
	load := func(context.Context) (string, error) {
		close(started)
		<-release
		return "late", nil
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _, _ = c.GetOrLoad(context.Background(), "k", load)
	}()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if _, _, err := c.GetOrLoad(ctx, "k", load); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("waiter err = %v, want deadline exceeded", err)
	}
	close(release)
	<-done
}

func TestMaxEntriesEvictsOldest(t *testing.T) {
	c := New[int](time.Hour, 2)
	now := time.Unix(1000, 0)
	c.now = func() time.Time { return now }

	load := func(v int) func(context.Context) (int, error) {
		return func(context.Context) (int, error) { return v, nil }
	}
	_, _, _ = c.GetOrLoad(context.Background(), "a", load(1))
	now = now.Add(time.Second)
	_, _, _ = c.GetOrLoad(context.Background(), "b", load(2))
	now = now.Add(time.Second)
	_, _, _ = c.GetOrLoad(context.Background(), "c", load(3))

	if v, hit, _ := c.GetOrLoad(context.Background(), "b", load(9)); !hit || v != 2 {
		t.Fatalf("b should still be cached, got (%d, %v)", v, hit)
	}
	if _, hit, _ := c.GetOrLoad(context.Background(), "a", load(9)); hit {
		t.Fatal("a should have been evicted")
	}
}

func TestPanicDoesNotWedgeInflight(t *testing.T) {
	c := New[string](time.Minute, 10)
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("expected panic to propagate")
			}
		}()
		_, _, _ = c.GetOrLoad(context.Background(), "k", func(context.Context) (string, error) {
			panic("loader failed")
		})
	}()
	v, hit, err := c.GetOrLoad(context.Background(), "k", func(context.Context) (string, error) {
		return "ok", nil
	})
	if err != nil || hit || v != "ok" {
		t.Fatalf("after panic = (%q, %v, %v)", v, hit, err)
	}
}
