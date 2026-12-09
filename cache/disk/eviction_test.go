package disk

import (
	"bytes"
	"context"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/buchgr/bazel-remote/v2/cache"
	testutils "github.com/buchgr/bazel-remote/v2/utils"
)

// Several eviction workers share a large backlog, and remove every file.
func TestParallelEvictionWorkers(t *testing.T) {
	var removed, running, maxRunning atomic.Int64
	onEvict := func(key string, value lruItem) {
		r := running.Add(1)
		for {
			m := maxRunning.Load()
			if r <= m || maxRunning.CompareAndSwap(m, r) {
				break
			}
		}
		time.Sleep(100 * time.Microsecond)
		running.Add(-1)
		removed.Add(1)
	}

	lru := NewSizedLRU(1<<30, onEvict, 0)
	for i := 0; i < 4; i++ {
		go lru.performQueuedEvictionsContinuously()
	}

	const n = 5000
	for i := 0; i < n; i++ {
		lru.appendEvictionToQueue(&entry{strconv.Itoa(i), lruItem{size: BlockSize, sizeOnDisk: BlockSize}})
	}

	deadline := time.Now().Add(10 * time.Second)
	for lru.queuedEvictionsSize.Load() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for evictions")
		}
		time.Sleep(time.Millisecond)
	}

	if removed.Load() != n {
		t.Fatalf("expected %d removed files, got %d", n, removed.Load())
	}
	if lru.numQueuedEvictions() != 0 {
		t.Fatalf("expected an empty eviction queue, found %d", lru.numQueuedEvictions())
	}
	if maxRunning.Load() < 2 {
		t.Errorf("expected evictions to run in parallel, max concurrency was %d", maxRunning.Load())
	}
}

func TestTrimTo(t *testing.T) {
	var evicted []string
	lru := NewSizedLRU(10*BlockSize, func(key string, _ lruItem) { evicted = append(evicted, key) }, 0)
	for i := 0; i < 10; i++ {
		if !lru.Add(strconv.Itoa(i), lruItem{size: BlockSize, sizeOnDisk: BlockSize}) {
			t.Fatal("failed to add item", i)
		}
	}

	// Limited by maxBytes.
	testutils.AssertEquals(t, int64(2*BlockSize), lru.trimTo(5*BlockSize, 2*BlockSize))
	testutils.AssertEquals(t, int64(8*BlockSize), lru.TotalSize())

	// Limited by the target size.
	testutils.AssertEquals(t, int64(3*BlockSize), lru.trimTo(5*BlockSize, 100*BlockSize))
	testutils.AssertEquals(t, int64(5*BlockSize), lru.TotalSize())

	// Nothing to do.
	testutils.AssertEquals(t, int64(0), lru.trimTo(5*BlockSize, 100*BlockSize))

	// The least recently used items were evicted.
	lru.performQueuedEvictions()
	testutils.AssertEquals(t, "0 1 2 3 4", joinKeys(evicted))
}

func joinKeys(keys []string) string {
	s := ""
	for i, k := range keys {
		if i > 0 {
			s += " "
		}
		s += k
	}
	return s
}

// newFullCache returns a cache that is full of numItems raw blobs of one
// block each, and whose evicted files are only removed once the returned
// channel is closed.
func newFullCache(t *testing.T, numItems int) (*diskCache, chan struct{}) {
	t.Helper()
	cacheDir := testutils.TempDir(t)
	t.Cleanup(func() { _ = os.RemoveAll(cacheDir) })

	ci, err := New(cacheDir, int64(numItems*BlockSize), WithAccessLogger(testutils.NewSilentLogger()),
		WithFsync(false), WithIdleTrimTargetPercent(100))
	if err != nil {
		t.Fatal(err)
	}
	c := ci.(*diskCache)

	gate := make(chan struct{})
	origOnEvict := c.lru.onEvict
	c.lru.onEvict = func(key string, value lruItem) {
		<-gate
		origOnEvict(key, value)
	}

	for i := 0; i < numItems; i++ {
		putRandomBlock(t, c)
	}
	return c, gate
}

func putRandomBlock(t *testing.T, c *diskCache) {
	t.Helper()
	data, hash := testutils.RandomDataAndHash(BlockSize)
	err := c.Put(context.Background(), cache.RAW, hash, int64(len(data)), bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
}

func putRandomBlockAsync(c *diskCache) chan error {
	done := make(chan error, 1)
	go func() {
		data, hash := testutils.RandomDataAndHash(BlockSize)
		done <- c.Put(context.Background(), cache.RAW, hash, int64(len(data)), bytes.NewReader(data))
	}()
	return done
}

// Writes wait while the eviction backlog is too large, and continue once
// evicted files have been removed.
func TestBackpressureWaitsForEvictions(t *testing.T) {
	c, gate := newFullCache(t, 10)
	c.evictionBacklogLimit = 1
	c.maxBackpressureWait = time.Minute

	// This write evicts an item, which cannot be removed yet.
	putRandomBlock(t, c)
	if c.lru.queuedEvictionsSize.Load() == 0 {
		t.Fatal("expected an eviction backlog")
	}

	done := putRandomBlockAsync(c)
	select {
	case err := <-done:
		t.Fatal("expected the write to wait for the eviction backlog, got", err)
	case <-time.After(300 * time.Millisecond):
	}

	close(gate)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the write did not continue after evictions caught up")
	}
}

// Writes do not wait forever if evictions do not make progress.
func TestBackpressureTimeout(t *testing.T) {
	c, gate := newFullCache(t, 10)
	defer close(gate)
	c.evictionBacklogLimit = 1
	c.maxBackpressureWait = 200 * time.Millisecond

	putRandomBlock(t, c)

	start := time.Now()
	select {
	case err := <-putRandomBlockAsync(c):
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the write waited too long")
	}
	if elapsed := time.Since(start); elapsed < 200*time.Millisecond {
		t.Errorf("expected the write to wait for the backpressure timeout, it took %s", elapsed)
	}
}

// The cache is only trimmed while there are few writes.
func TestTrimIfIdle(t *testing.T) {
	c, gate := newFullCache(t, 100)
	close(gate)
	c.idleTrimTarget = 50 * BlockSize

	// Busy: more than idleMaxPuts writes since the last check.
	var lastPuts int64
	if n := c.trimIfIdle(&lastPuts); n != 0 {
		t.Fatalf("expected no trimming while busy, evicted %d bytes", n)
	}

	// Idle: trims in steps of 1% of the max size, down to the target.
	for {
		waitForEvictions(t, c)
		if c.trimIfIdle(&lastPuts) == 0 {
			break
		}
	}

	_, _, numItems, _ := c.Stats()
	if numItems != 50 {
		t.Fatalf("expected the cache to be trimmed to 50 items, found %d", numItems)
	}
}
