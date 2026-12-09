package disk

import (
	"container/list"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"sync/atomic"

	"github.com/buchgr/bazel-remote/v2/cache"
	"github.com/prometheus/client_golang/prometheus"
)

// EvictCallback is the type of callbacks that are invoked when items are evicted.
type EvictCallback func(key string, value lruItem)

// SizedLRU is an LRU cache that will keep its total size below maxSize by evicting
// items.
// SizedLRU is not thread-safe.
type SizedLRU struct {
	// Eviction double-linked list. Most recently accessed elements are at the front.
	ll *list.List
	// Map to access the items in O(1) time
	cache map[string]*list.Element

	// Total cache size including reserved bytes and estimated filesystem overhead.
	currentSize int64

	// Total size of all blobs in uncompressed form.
	// This does not include reserved space.
	uncompressedSize int64

	// Number of bytes reserved for incoming blobs.
	reservedSize int64

	// SizedLRU will evict items as needed to maintain the total size of the
	// cache below maxSize.
	maxSize int64

	// Evicted entries removed from ll, but not yet removed from the file
	// system, protected by evictMu (not diskCache.mu). Note that one
	// single new large file can result in evicting thousands of small
	// old files. And on high load, with many new files, the queue of
	// evicting entries can grow very quickly.
	//
	// The removal of evicted files asynchronously improves the latency for
	// Put requests, by allowing them to start writing the file earlier.
	// This also improves latency for other requests by not having to hold
	// the diskCache.mu mutex during file system remove syscalls.
	evictMu          sync.Mutex
	pendingEvictions []*entry

	// Wakes up an eviction worker when there are pending evictions.
	evictionWakeup chan struct{}

	// Closed and replaced (under evictMu) whenever a batch of evicted
	// files has been removed, to wake up writes that wait for the
	// eviction backlog to shrink.
	evictionProgress chan struct{}

	onEvict EvictCallback

	gaugeCacheSizeBytes      prometheus.Gauge
	gaugeCacheSizeBytesLimit *prometheus.GaugeVec
	gaugeCacheLogicalBytes   prometheus.Gauge
	counterEvictedBytes      prometheus.Counter
	counterOverwrittenBytes  prometheus.Counter

	summaryCacheItemBytes prometheus.Summary

	// Peak value of: currentSize + currentlyEvictingSize
	// Type is uint64 instead of int64 in order to allow representing also
	// large, rejected reservations that would have resulted in values above
	// the int64 maxSizeHardLimit.
	totalDiskSizePeak uint64

	// Configured max allowed bytes on disk for the cache, including files
	// queued for eviction but not yet removed. Value <= 0 means no
	// limit. The maxSizeHardLimit is expected to be configured higher than
	// maxSize (e.g., 5% higher) to allow the asynchronous removal to catch
	// up after peaks of file writes.
	maxSizeHardLimit int64

	// Number of bytes currently being evicted (removed from lru but not
	// yet removed from disk). Is allowed to be accessed and changed
	// without holding the diskCache.mu lock.
	queuedEvictionsSize atomic.Int64
}

type entry struct {
	// This is used to identify cache items. For non-test code,
	// this is a string of the form "<keyspace>/<hash>"
	key string

	value lruItem
}

// Actual disk usage will be estimated by rounding file sizes up to the
// nearest multiple of this number.
const BlockSize = 4096

// NewSizedLRU returns a new SizedLRU cache
func NewSizedLRU(maxSize int64, onEvict EvictCallback, initialCapacity int) SizedLRU {
	return SizedLRU{
		maxSize: maxSize,
		ll:      list.New(),
		cache:   make(map[string]*list.Element, initialCapacity),
		onEvict: onEvict,

		gaugeCacheSizeBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "bazel_remote_disk_cache_size_bytes",
			Help: "The peak number of bytes in the disk backend for the previous 30 second period.",
		}),
		gaugeCacheSizeBytesLimit: prometheus.NewGaugeVec(
			prometheus.GaugeOpts{
				Name: "bazel_remote_disk_cache_size_bytes_limit",
				Help: "The currently configured limits of different types, e.g. for when disk cache evicts data or rejects requests.",
			},
			[]string{"type"},
		),
		gaugeCacheLogicalBytes: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "bazel_remote_disk_cache_logical_bytes",
			Help: "The current number of bytes in the disk backend if they were uncompressed",
		}),
		counterEvictedBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "bazel_remote_disk_cache_evicted_bytes_total",
			Help: "The total number of bytes evicted from disk backend, due to full cache",
		}),
		counterOverwrittenBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "bazel_remote_disk_cache_overwritten_bytes_total",
			Help: "The total number of bytes removed from disk backend, due to put of already existing key",
		}),
		summaryCacheItemBytes: prometheus.NewSummary(prometheus.SummaryOpts{
			Name: "bazel_remote_disk_cache_entry_bytes",
			Help: "Size of cache entries",
			Objectives: map[float64]float64{
				0.5:  0.05,
				0.9:  0.01,
				0.99: 0.001,
				1:    0,
			},
		}),
		evictionWakeup:   make(chan struct{}, 1),
		evictionProgress: make(chan struct{}),
	}
}

func (c *SizedLRU) RegisterMetrics() {
	prometheus.MustRegister(c.gaugeCacheSizeBytes)
	prometheus.MustRegister(c.gaugeCacheSizeBytesLimit)
	prometheus.MustRegister(c.gaugeCacheLogicalBytes)
	prometheus.MustRegister(c.counterEvictedBytes)
	prometheus.MustRegister(c.counterOverwrittenBytes)
	prometheus.MustRegister(c.summaryCacheItemBytes)

	// Set gauges to constant configured values to help visualize configured limits
	// and in particular help tuning max_size_hard_limit configuration by comparing it
	// against peak values of the bazel_remote_disk_cache_size_bytes prometheus gauge
	// and give awareness about if getting close to rejecting requests.
	c.gaugeCacheSizeBytesLimit.WithLabelValues("evict").Set(float64(c.maxSize))
	if c.maxSizeHardLimit > 0 {
		c.gaugeCacheSizeBytesLimit.WithLabelValues("reject").Set(float64(c.maxSizeHardLimit))
	}
}

// addLoaded adds an item that was found on disk when loading the cache
// directory. It is put at the back of the LRU list, ie it becomes the least
// recently used item, so items must be added in order from most recently
// used to least recently used. This allows requests to be served while
// loading: items added by requests are always more recent than the files
// that were already on disk.
//
// If the item is not added, it is queued for removal from disk. That
// happens if there is no room left for it (every item in the cache is
// more recent), or if the key is already present with another file
// (a duplicate, or a newer file written by a request while loading).
//
// Returns true if the item was added to the index.
// Note that diskCache.mu mutex must be held when invoking this method.
func (c *SizedLRU) addLoaded(key string, value lruItem) bool {
	if ee, ok := c.cache[key]; ok {
		existing := ee.Value.(*entry).value
		if existing.random == value.random && existing.legacy == value.legacy {
			// This is the same file, it was committed by a request
			// after the directory was scanned.
			return false
		}

		c.appendEvictionToQueue(&entry{key, value})
		return false
	}

	size := roundUp4k(value.sizeOnDisk)
	if size > c.maxSize || c.currentSize+size > c.maxSize {
		c.counterEvictedBytes.Add(float64(value.sizeOnDisk))
		c.appendEvictionToQueue(&entry{key, value})
		return false
	}

	c.cache[key] = c.ll.PushBack(&entry{key, value})
	c.currentSize += size
	c.uncompressedSize += roundUp4k(value.size)

	return true
}

// finishLoading publishes aggregate metrics after loading existing files.
// Note that diskCache.mu mutex must be held when invoking this method.
func (c *SizedLRU) finishLoading() {
	c.gaugeCacheLogicalBytes.Set(float64(c.uncompressedSize))
}

// Add adds a (key, value) to the cache, evicting items as necessary.
// Add returns false and does not add the item if the item size is
// larger than the maximum size of the cache, or if the item cannot
// be added to the cache because too much space is reserved.
//
// Note that this function rounds file sizes up to the nearest
// BlockSize (4096) bytes, as an estimate of actual disk usage since
// most linux filesystems default to 4kb blocks.
func (c *SizedLRU) Add(key string, value lruItem) (ok bool) {

	roundedUpSizeOnDisk := roundUp4k(value.sizeOnDisk)

	if roundedUpSizeOnDisk > c.maxSize {
		return false
	}

	// The files are already stored on disk when Add is invoked, therefore
	// it is not motivated to reject based on maxSizeHardLimit. The check
	// against maxSize is considered sufficient. However, invoke
	// calcTotalDiskSizeAndUpdatePeak to update the peak value. The peak
	// value is updated BEFORE triggering new evictions, to make the
	// metrics reflect that both the new file and the files it
	// evicts/replaces exists at disk at same time for a short period of
	// time (unless Reserve method was used and evicted them).
	c.calcTotalDiskSizeAndUpdatePeak(roundedUpSizeOnDisk)

	var sizeDelta, uncompressedSizeDelta int64
	if ee, ok := c.cache[key]; ok {
		sizeDelta = roundedUpSizeOnDisk - roundUp4k(ee.Value.(*entry).value.sizeOnDisk)
		if c.reservedSize+sizeDelta > c.maxSize {
			return false
		}
		uncompressedSizeDelta = roundUp4k(value.size) - roundUp4k(ee.Value.(*entry).value.size)
		c.ll.MoveToFront(ee)
		c.counterOverwrittenBytes.Add(float64(ee.Value.(*entry).value.sizeOnDisk))

		kv := ee.Value.(*entry)
		kvCopy := &entry{kv.key, kv.value}
		c.appendEvictionToQueue(kvCopy)

		ee.Value.(*entry).value = value
	} else {
		sizeDelta = roundedUpSizeOnDisk
		if c.reservedSize+sizeDelta > c.maxSize {
			return false
		}
		uncompressedSizeDelta = roundUp4k(value.size)
		ele := c.ll.PushFront(&entry{key, value})
		c.cache[key] = ele
	}

	// Eviction. This is needed even if the key was already present, since the size of the
	// value might have changed, pushing the total size over maxSize.
	for c.currentSize+sizeDelta > c.maxSize {
		ele := c.ll.Back()
		if ele != nil {
			c.removeElement(ele)
		}
	}

	c.currentSize += sizeDelta
	c.uncompressedSize += uncompressedSizeDelta

	c.gaugeCacheLogicalBytes.Set(float64(c.uncompressedSize))
	c.summaryCacheItemBytes.Observe(float64(sizeDelta))

	return true
}

// Get looks up a key in the cache. The lruItem is only valid if *list.Element is not nil.
func (c *SizedLRU) Get(key string) (lruItem, *list.Element) {
	if ele, hit := c.cache[key]; hit {
		c.ll.MoveToFront(ele)
		return ele.Value.(*entry).value, ele
	}

	return lruItem{}, nil
}

// Remove removes a (key, value) from the cache.
func (c *SizedLRU) RemoveKey(key string) {
	if elem, hit := c.cache[key]; hit {
		c.removeElement(elem)
		c.gaugeCacheLogicalBytes.Set(float64(c.uncompressedSize))
	}
}

// Remove a *list.Element from the cache.
func (c *SizedLRU) RemoveElement(elem *list.Element) {
	c.removeElement(elem)
	c.gaugeCacheLogicalBytes.Set(float64(c.uncompressedSize))
}

// Len returns the number of items in the cache
func (c *SizedLRU) Len() int {
	return len(c.cache)
}

func (c *SizedLRU) TotalSize() int64 {
	return c.currentSize
}

func (c *SizedLRU) UncompressedSize() int64 {
	return c.uncompressedSize
}

func (c *SizedLRU) ReservedSize() int64 {
	return c.reservedSize
}

func (c *SizedLRU) MaxSize() int64 {
	return c.maxSize
}

// This assumes that a is positive, b is non-negative, and c is positive.
func sumLargerThan(a, b, c int64) bool {
	sum := a + b
	if sum > c {
		return true
	}

	if sum <= 0 {
		// This indicates int64 overflow occurred.
		return true
	}

	return false
}

var errReservation = errors.New("internal reservation error")

func (c *SizedLRU) Reserve(size int64) error {
	if size == 0 {
		return nil
	}

	if size < 0 {
		return &cache.Error{
			Code: http.StatusBadRequest,
			Text: fmt.Sprintf("Invalid negative blob size: %d", size),
		}
	}

	if size > c.maxSize {
		// Classified as http.StatusBadRequest because the current
		// configuration does not support it, and retrying will not
		// resolve the issue.
		return &cache.Error{
			Code: http.StatusBadRequest,
			Text: fmt.Sprintf("Unable to reserve space for blob (size: %d) larger than cache size %d", size, c.maxSize),
		}
	}

	if sumLargerThan(size, c.reservedSize, c.maxSize) {
		// If size + c.reservedSize is larger than c.maxSize
		// then we cannot evict enough items to make enough
		// space. Classified as http.StatusInsufficientStorage because
		// retrying may resolve the issue.
		return &cache.Error{
			Code: http.StatusInsufficientStorage,
			Text: fmt.Sprintf("The item (%d) + reserved space (%d) is larger than the cache's maximum size (%d).", size, c.reservedSize, c.maxSize),
		}
	}

	// Note that the calculated value and the potentially updated peak
	// value, includes the value tried to be reserved. In other words,
	// the peak value is updated even if the limit is exceeded, and the
	// reservation rejected. That is on purpose to allow using the
	// prometheus gague of the peak value to understand why reservations
	// are rejected. That gauge is an aid for tuning disk size limit,
	// and it is therefore beneficial that the same calculated
	// value (returned as totalDiskSizeNow) is used both for the metrics
	// gauge and the logic for deciding about rejection.
	totalDiskSizeNow := c.calcTotalDiskSizeAndUpdatePeak(size)

	if c.maxSizeHardLimit > 0 && totalDiskSizeNow > (uint64(c.maxSizeHardLimit)) {

		// Reject and let the client decide about retries. E.g., a bazel
		// client either building locally or with
		// --remote_local_fallback, can choose to have minimal number
		// of retries since uploading the build result is not
		// critical. And a client depending on remote execution
		// where upload is critical can choose a large number of
		// retries. Retrying only critical writes increases the chance
		// for bazel-remote to recover from the overload more quickly.
		// Note that bazel-remote can continue serving reads even when
		// overloaded by writes, e.g., when SSD's write IOPS capacity
		// is overloaded but reads can be served from operating
		// system's file system cache in RAM.
		return &cache.Error{
			Code: http.StatusInsufficientStorage,
			Text: fmt.Sprintf("Out of disk space, due to too large or too many concurrent cache requests. Needed %d but limit is %d bytes. Please try again later.", totalDiskSizeNow, c.maxSizeHardLimit),
		}
	}

	// Evict elements until we are able to reserve enough space.
	for sumLargerThan(size, c.currentSize, c.maxSize) {
		ele := c.ll.Back()
		if ele != nil {
			c.removeElement(ele)
		} else {
			return internalErr(errReservation) // This should have been caught at the start.
		}
	}

	c.currentSize += size
	c.reservedSize += size
	return nil
}

func (c *SizedLRU) Unreserve(size int64) error {
	if size == 0 {
		return nil
	}

	if size < 0 {
		return fmt.Errorf("INTERNAL ERROR: should not try to unreserve negative value: %d", size)
	}

	newC := c.currentSize - size
	newR := c.reservedSize - size

	if newC < 0 || newR < 0 {
		return fmt.Errorf("INTERNAL ERROR: failed to unreserve: %d", size)
	}

	c.currentSize = newC
	c.reservedSize = newR

	return nil
}

func (c *SizedLRU) removeElement(e *list.Element) {
	c.ll.Remove(e)
	kv := e.Value.(*entry)
	delete(c.cache, kv.key)
	c.currentSize -= roundUp4k(kv.value.sizeOnDisk)
	c.uncompressedSize -= roundUp4k(kv.value.size)
	c.counterEvictedBytes.Add(float64(kv.value.sizeOnDisk))
	c.appendEvictionToQueue(kv)
}

// Round n up to the nearest multiple of BlockSize (4096).
func roundUp4k(n int64) int64 {
	return (n + BlockSize - 1) & -BlockSize
}

// Get the back item of the LRU cache.
func (c *SizedLRU) getTailItem() (string, lruItem, bool) {
	ele := c.ll.Back()
	if ele != nil {
		kv := ele.Value.(*entry)
		return kv.key, kv.value, true
	}
	return "", lruItem{}, false
}

// trimTo evicts least recently used items until the cache size is at most
// target bytes, or until maxBytes have been evicted. Returns the number of
// bytes evicted.
// Note that diskCache.mu mutex must be held when invoking this method.
func (c *SizedLRU) trimTo(target int64, maxBytes int64) int64 {
	var evicted int64
	for c.currentSize > target && evicted < maxBytes {
		ele := c.ll.Back()
		if ele == nil {
			break
		}
		size := roundUp4k(ele.Value.(*entry).value.sizeOnDisk)
		c.removeElement(ele)
		evicted += size
	}
	if evicted > 0 {
		c.gaugeCacheLogicalBytes.Set(float64(c.uncompressedSize))
	}
	return evicted
}

// Append an entry to the eviction queue. The entry must have been removed
// from SizedLRU.ll before being sent to this method.
//
// The diskCache.mu mutex should be held when invoking this method.
func (c *SizedLRU) appendEvictionToQueue(e *entry) {
	c.queuedEvictionsSize.Add(e.value.sizeOnDisk)

	c.evictMu.Lock()
	c.pendingEvictions = append(c.pendingEvictions, e)
	c.evictMu.Unlock()

	c.wakeEvictionWorker()
}

func (c *SizedLRU) wakeEvictionWorker() {
	select {
	case c.evictionWakeup <- struct{}{}:
	default: // A wakeup is already pending.
	}
}

// numQueuedEvictions returns the number of entries waiting to be removed.
func (c *SizedLRU) numQueuedEvictions() int {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()
	return len(c.pendingEvictions)
}

// takeEvictions removes up to max entries from the front of the eviction
// queue (all of them if max <= 0), and returns them along with the number
// of entries left in the queue.
func (c *SizedLRU) takeEvictions(max int) ([]*entry, int) {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()

	n := len(c.pendingEvictions)
	if max > 0 && n > max {
		n = max
	}
	batch := c.pendingEvictions[:n:n]
	c.pendingEvictions = c.pendingEvictions[n:]
	if len(c.pendingEvictions) == 0 {
		c.pendingEvictions = nil // Release the underlying array.
	}
	return batch, len(c.pendingEvictions)
}

// evictionProgressChan returns a channel that is closed the next time
// evicted files have been removed.
func (c *SizedLRU) evictionProgressChan() <-chan struct{} {
	c.evictMu.Lock()
	defer c.evictMu.Unlock()
	return c.evictionProgress
}

func (c *SizedLRU) signalEvictionProgress() {
	c.evictMu.Lock()
	close(c.evictionProgress)
	c.evictionProgress = make(chan struct{})
	c.evictMu.Unlock()
}

func (c *SizedLRU) removeEvictedFiles(entries []*entry) {
	for _, kv := range entries {
		c.onEvict(kv.key, kv.value)
		c.queuedEvictionsSize.Add(-kv.value.sizeOnDisk)
	}
	if len(entries) > 0 {
		c.signalEvictionProgress()
	}
}

// Remove all evicted files that are currently queued from the file system.
// Note that this method may be invoked without holding the diskCache.mu mutex.
func (c *SizedLRU) performQueuedEvictions() {
	entries, _ := c.takeEvictions(0)
	c.removeEvictedFiles(entries)
}

// The number of evicted files an eviction worker removes before checking
// for more work, which lets several workers share a large backlog.
const evictionBatchSize = 256

// Remove evicted files from the file system, forever. Several workers can
// run concurrently. Note that this method may be invoked without holding
// the diskCache.mu mutex.
func (c *SizedLRU) performQueuedEvictionsContinuously() {
	for {
		batch, remaining := c.takeEvictions(evictionBatchSize)
		if len(batch) == 0 {
			<-c.evictionWakeup
			continue
		}
		if remaining > 0 {
			// Let another worker help with the rest.
			c.wakeEvictionWorker()
		}
		c.removeEvictedFiles(batch)
	}
}

// Note that this function only needs to be called when the disk size usage
// can grow (e.g., from Reserve and Add, but not from Remove).
// Note that diskCache.mu mutex must be held when invoking this method.
func (c *SizedLRU) calcTotalDiskSizeAndUpdatePeak(sizeOfNewFile int64) uint64 {
	totalDiskSizeNow := uint64(c.currentSize) + uint64(c.queuedEvictionsSize.Load()) + uint64(sizeOfNewFile)
	if totalDiskSizeNow > c.totalDiskSizePeak {
		c.totalDiskSizePeak = totalDiskSizeNow
	}
	return totalDiskSizeNow
}

// Note that diskCache.mu mutex must be held when invoking this method.
func (c *SizedLRU) shiftToNextMetricPeriod() {
	c.gaugeCacheSizeBytes.Set(float64(c.totalDiskSizePeak))
	c.totalDiskSizePeak = uint64(c.currentSize) + uint64(c.queuedEvictionsSize.Load())
}
