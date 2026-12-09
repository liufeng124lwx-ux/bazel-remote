package disk

import (
	"fmt"
	"log"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/buchgr/bazel-remote/v2/cache"
	"github.com/buchgr/bazel-remote/v2/cache/disk/casblob"
	"github.com/buchgr/bazel-remote/v2/cache/disk/zstdimpl"
	"github.com/buchgr/bazel-remote/v2/utils/tempfile"
	"github.com/buchgr/bazel-remote/v2/utils/validate"

	"github.com/djherbis/atime"

	"github.com/prometheus/client_golang/prometheus"

	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/semaphore"
)

const lowercaseDSStoreFile = ".ds_store"

// New returns a new instance of a filesystem-based cache rooted at `dir`,
// with a maximum size of `maxSizeBytes` bytes and `opts` Options set.
func New(dir string, maxSizeBytes int64, opts ...Option) (Cache, error) {

	err := os.MkdirAll(dir, os.ModePerm)
	if err != nil {
		return nil, err
	}

	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return nil, err
	}

	zi, err := zstdimpl.Get("go")
	if err != nil {
		return nil, err
	}

	c := diskCache{
		dir: dir,

		// Not using config here, to avoid test import cycles.
		storageMode:      casblob.Zstandard,
		zstd:             zi,
		maxBlobSize:      math.MaxInt64,
		maxProxyBlobSize: math.MaxInt64,
		fsync:            true,
		startTime:        time.Now(),

		maxBufferedBlobSize: defaultMaxBufferedBlobSize,
		bufferSem:           semaphore.NewWeighted(maxBufferedBytes),
		maxBackpressureWait: defaultMaxBackpressureWait,

		counterBackpressureWaits: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "bazel_remote_disk_cache_backpressure_waits_total",
			Help: "The number of writes that waited for evicted files to be removed from disk.",
		}),

		gaugeCacheAge: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "bazel_remote_disk_cache_longest_item_idle_time_seconds",
			Help: "The idle time (now - atime) of the last item in the LRU cache, updated once per minute. Depending on filesystem mount options (e.g. relatime), the resolution may be measured in 'days' and not accurate to the second. If using noatime this will be 0.",
		}),
	}

	cc := CacheConfig{diskCache: &c}

	// Apply options.
	for _, o := range opts {
		err = o(&cc)
		if err != nil {
			return nil, err
		}
	}

	// Acquire 1 of these before starting filesystem writes, or reject
	// filesystem writes upon failure. Each blocking file syscall uses an
	// OS thread, and Go crashes if it needs more than 10,000 of them.
	// But limiting the concurrency much further makes writes faster:
	// many concurrent file creations contend for filesystem locks. On
	// APFS, 1000 concurrent clients got ~10x the throughput with a limit
	// of 16 compared to 3000. Small blobs are read from the client before
	// acquiring the semaphore, so slow clients do not hold on to it.
	diskWriteConcurrency := cc.diskWriteConcurrency
	if diskWriteConcurrency <= 0 {
		diskWriteConcurrency = defaultDiskWriteConcurrency()
	}
	c.diskWaitSem = semaphore.NewWeighted(diskWriteConcurrency)
	log.Printf("Limiting concurrent disk writes to %d\n", diskWriteConcurrency)

	// Create the directory structure.
	hexLetters := []byte("0123456789abcdef")
	for _, c1 := range hexLetters {
		for _, c2 := range hexLetters {
			subDir := string(c1) + string(c2)
			err := os.MkdirAll(filepath.Join(dir, cache.CAS.DirName(), subDir), os.ModePerm)
			if err != nil {
				return nil, err
			}
			err = os.MkdirAll(filepath.Join(dir, cache.AC.DirName(), subDir), os.ModePerm)
			if err != nil {
				return nil, err
			}
			err = os.MkdirAll(filepath.Join(dir, cache.RAW.DirName(), subDir), os.ModePerm)
			if err != nil {
				return nil, err
			}
		}
	}

	err = c.migrateDirectories()
	if err != nil {
		return nil, fmt.Errorf("attempting to migrate the old directory structure failed: %w", err)
	}
	if !c.fsync {
		log.Println("fsync of cache blobs: disabled")
	}

	c.initLRU(maxSizeBytes, cc)

	if cc.loadInBackground {
		log.Println("Loading existing cache files in the background, " +
			"they will be cache misses until they are loaded.")
		go func() {
			err := c.loadExistingFiles(false)
			c.startIdleTrimming()
			if err != nil {
				// The files that were not loaded are not tracked by
				// the index, and are not evicted. But the cache still
				// works, which is better than not starting at all.
				log.Printf("ERROR: loading of existing cache entries failed, "+
					"files that were not loaded will not be served or evicted: %v", err)
			}
		}()
	} else {
		err = c.loadExistingFiles(true)
		if err != nil {
			return nil, fmt.Errorf("loading of existing cache entries failed due to error: %w", err)
		}
		c.startIdleTrimming()
	}

	if cc.metrics == nil {
		return &c, nil
	}

	cc.metrics.diskCache = &c

	return cc.metrics, nil
}

func (c *diskCache) migrateDirectories() error {
	err := migrateDirectory(c.dir, cache.AC)
	if err != nil {
		return err
	}
	err = migrateDirectory(c.dir, cache.CAS)
	if err != nil {
		return err
	}
	err = migrateDirectory(c.dir, cache.RAW)
	if err != nil {
		return err
	}
	return nil
}

func migrateDirectory(baseDir string, kind cache.EntryKind) error {
	sourceDir := path.Join(baseDir, kind.String())

	_, err := os.Stat(sourceDir)
	if os.IsNotExist(err) {
		return nil
	}

	log.Println("Migrating files (if any) to new directory structure:", sourceDir)

	listing, err := os.ReadDir(sourceDir)
	if err != nil {
		return err
	}

	// The v0 directory structure was lowercase sha256 hash filenames
	// stored directly in the ac/ and cas/ directories.

	// The v1 directory structure has subdirs for each two lowercase
	// hex character pairs.
	v1DirRegex := regexp.MustCompile("^[a-f0-9]{2}$")

	targetDir := path.Join(baseDir, kind.DirName())

	itemChan := make(chan os.DirEntry)
	errChan := make(chan error)

	var wg sync.WaitGroup
	for i := 0; i < runtime.NumCPU(); i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			for item := range itemChan {

				oldName := item.Name()
				oldNamePath := filepath.Join(sourceDir, oldName)

				if item.IsDir() {
					if !v1DirRegex.MatchString(oldName) {
						// Warn about non-v1 subdirectories.
						log.Println("Warning: unexpected directory", oldNamePath)
					}

					destDir := filepath.Join(targetDir, oldName[:2])
					err := migrateV1Subdir(oldNamePath, destDir, kind)
					if err != nil {
						log.Printf("Warning: failed to read subdir %q: %s",
							oldNamePath, err)
						continue
					}

					continue
				}

				if !item.Type().IsRegular() {
					log.Println("Warning: skipping non-regular file:", oldNamePath)
					continue
				}

				if !validate.HashKeyRegex.MatchString(oldName) {
					log.Println("Warning: skipping unexpected file:", oldNamePath)
					continue
				}

				src := filepath.Join(sourceDir, oldName)

				// Add a not-so-random "random" string. This should be OK
				// since there is probably only be one file for this hash.
				dest := filepath.Join(targetDir, oldName[:2], oldName+"-222444666")
				if kind == cache.CAS {
					dest += ".v1"
				}

				// TODO: make this work across filesystems?
				err := os.Rename(src, dest)
				if err != nil {
					errChan <- err
					return
				}
			}
		}()
	}

	err = nil
	numItems := len(listing)
	i := 1
	for _, item := range listing {
		select {
		case itemChan <- item:
			log.Printf("Migrating %s item(s) %d/%d, %s\n", sourceDir, i, numItems, item.Name())
			i++
		case err = <-errChan:
			log.Println("Encountered error while migrating files:", err)
			close(itemChan)
		}
	}
	close(itemChan)
	wg.Wait()

	if err != nil {
		return err
	}

	// Remove the empty directories.
	return os.RemoveAll(sourceDir)
}

func migrateV1Subdir(oldDir string, destDir string, kind cache.EntryKind) error {
	listing, err := os.ReadDir(oldDir)
	if err != nil {
		return err
	}

	if kind == cache.CAS {
		for _, item := range listing {

			name := item.Name()

			oldPath := path.Join(oldDir, name)

			if !validate.HashKeyRegex.MatchString(name) {
				if strings.ToLower(name) == lowercaseDSStoreFile {
					_ = os.Remove(oldPath)
					continue
				}

				return fmt.Errorf("unexpected file: %s", oldPath)
			}

			destPath := path.Join(destDir, name) + "-556677.v1"
			err = os.Rename(oldPath, destPath)
			if err != nil {
				return fmt.Errorf("failed to migrate CAS blob %s: %w",
					oldPath, err)
			}
		}

		return os.Remove(oldDir)
	}

	for _, item := range listing {
		name := item.Name()

		oldPath := path.Join(oldDir, name)

		if !validate.HashKeyRegex.MatchString(name) {
			if strings.ToLower(name) == lowercaseDSStoreFile {
				_ = os.Remove(oldPath)
				continue
			}

			return fmt.Errorf("unexpected file: %s %s", oldPath, name)
		}

		destPath := path.Join(destDir, name) + "-112233"

		// TODO: support cross-filesystem migration.
		err = os.Rename(oldPath, destPath)
		if err != nil {
			return fmt.Errorf("failed to migrate blob %s: %w", oldPath, err)
		}
	}

	return nil
}

// Metadata for an lruItem.
type keyAndAtime struct {
	lookupKey string

	// atime of the file.
	ts time.Time
}

// The result of scanning a directory for cache items. This uses slices
// of pointers because it seems to perform better than slices of values.
// I suspect this might be due to a reduction of the amount of data to append.
type scanResult struct {
	// These will eventually populate the LRU index.
	item []*lruItem

	// Metadata for each item above. Both slices must be the same length.
	metadata []*keyAndAtime
}

// Implement the sort.Sort interface.
func (r scanResult) Len() int {
	return len(r.item)
}

func (r scanResult) Less(i, j int) bool {
	return r.metadata[i].ts.Before(r.metadata[j].ts)
}

func (r scanResult) Swap(i, j int) {
	r.item[i], r.item[j] = r.item[j], r.item[i]
	r.metadata[i], r.metadata[j] = r.metadata[j], r.metadata[i]
}

func (c *diskCache) scanDir() (scanResult, error) {

	numWorkers := runtime.NumCPU()
	if numWorkers < 4 {
		numWorkers = 4
	} else if numWorkers > 16 {
		numWorkers = 16 // Consider increasing the upper limit after more testing.
	}
	log.Println("Scanning cache directory with", numWorkers, "goroutines")

	dc := make(chan string, numWorkers) // Feed directory names to workers.
	dcClosed := false
	defer func() {
		if !dcClosed {
			close(dc)
		}
	}()

	scanResults := make(chan scanResult, numWorkers) // Received from workers.
	scanResultsClosed := false
	defer func() {
		if !scanResultsClosed {
			close(scanResults)
		}
	}()

	finalScanResult := scanResult{
		item:     []*lruItem{},
		metadata: []*keyAndAtime{},
	}

	received := make(chan struct{})

	go func() {
		for sr := range scanResults {
			finalScanResult.item = append(finalScanResult.item, sr.item...)
			finalScanResult.metadata = append(finalScanResult.metadata, sr.metadata...)
		}
		received <- struct{}{}
	}()

	dirListers := new(errgroup.Group)

	// compressed CAS items: <hash>-<logical size>-<random digits/ascii letters>
	// uncompressed CAS items: <hash>-<logical size>-<random digits/ascii letters>.v1
	// AC and RAW items: <hash>-<random digits/ascii letters>
	re := regexp.MustCompile(`^([a-f0-9]{64})(?:-([1-9][0-9]*))?-([0-9a-zA-Z]+)(\.v1)?$`)

	// Ignore lost+found dirs, which are automatically created in the
	// root dir of some unix style filesystems.
	const lostAndFound = "lost+found"

	for i := 0; i < numWorkers; i++ {
		dirListers.Go(func() error {
			for d := range dc {
				dirName := path.Join(c.dir, d)

				var lookupKeyPrefix string
				if strings.HasPrefix(d, "cas.v2/") {
					lookupKeyPrefix = "cas/"
				} else if strings.HasPrefix(d, "ac.v2/") {
					lookupKeyPrefix = "ac/"
				} else if strings.HasPrefix(d, "raw.v2/") {
					lookupKeyPrefix = "raw/"
				} else {
					// Not reached: only these directories are sent.
					return fmt.Errorf("unrecognised directory in cache dir: %q", dirName)
				}

				des, err := os.ReadDir(dirName)
				if err != nil {
					return err
				}

				item := make([]*lruItem, len(des))
				item_values := make([]lruItem, len(des))
				metadata := make([]*keyAndAtime, len(des))
				metadata_values := make([]keyAndAtime, len(des))

				n := 0 // The number of items to return for this dir.
				for _, de := range des {
					name := de.Name()
					filePath := path.Join(dirName, name)

					if de.IsDir() {
						if name != lostAndFound {
							c.ignoreFile(filePath, "unexpected directory")
						}
						continue
					}

					if strings.ToLower(name) == lowercaseDSStoreFile {
						continue
					}

					info, err := de.Info()
					if err != nil {
						if !os.IsNotExist(err) {
							c.ignoreFile(filePath, fmt.Sprintf("failed to get file info: %v", err))
						}
						continue
					}

					if strings.HasSuffix(name, tempfile.Suffix) {
						c.removeStaleTempfile(filePath, info)
						continue
					}

					if !info.Mode().IsRegular() {
						c.ignoreFile(filePath, "not a regular file")
						continue
					}

					sm := re.FindStringSubmatch(name)
					if len(sm) != 5 || len(sm[3]) == 0 {
						c.ignoreFile(filePath, "unrecognized file name")
						continue
					}

					hash := sm[1]

					item[n] = &item_values[n]
					metadata[n] = &metadata_values[n]

					metadata[n].lookupKey = lookupKeyPrefix + hash

					item[n].sizeOnDisk = info.Size()
					item[n].size = item[n].sizeOnDisk
					if len(sm[2]) > 0 {
						item[n].size, err = strconv.ParseInt(sm[2], 10, 64)
						if err != nil {
							c.ignoreFile(filePath, fmt.Sprintf("failed to parse size: %v", err))
							continue
						}
					}

					item[n].random = sm[3]
					item[n].legacy = sm[4] == ".v1"

					metadata[n].ts = atime.Get(info)

					n++
				}

				scanResults <- scanResult{
					item:     item[:n],
					metadata: metadata[:n],
				}
			}

			return nil
		})
	}

	des, err := os.ReadDir(c.dir)
	if err != nil {
		return scanResult{}, fmt.Errorf("failed to read cache dir %q: %w", c.dir, err)
	}

	dre := regexp.MustCompile(`^[a-f0-9]{2}$`)

	for _, de := range des {
		name := de.Name()

		if name == lostAndFound || strings.ToLower(name) == lowercaseDSStoreFile {
			continue
		}

		if !de.IsDir() || (name != "ac.v2" && name != "cas.v2" && name != "raw.v2") {
			// For example files created by macOS (.Spotlight-V100,
			// .fseventsd, ._* files) if the cache dir is the root of
			// a volume. They are not ours, leave them alone.
			c.ignoreFile(path.Join(c.dir, name), "unexpected entry in cache dir")
			continue
		}

		dir := path.Join(c.dir, name)
		des2, err := os.ReadDir(dir)
		if err != nil {
			return scanResult{}, err
		}

		for _, de2 := range des2 {
			name2 := de2.Name()

			dirPath := path.Join(name, name2)

			if name2 == lostAndFound || strings.ToLower(name2) == lowercaseDSStoreFile {
				continue
			}

			if !de2.IsDir() || !dre.MatchString(name2) {
				c.ignoreFile(path.Join(c.dir, dirPath), "unexpected entry in cache dir")
				continue
			}

			dc <- dirPath
		}
	}

	close(dc) // Ensure that the workers exit their range loop.
	dcClosed = true

	err = dirListers.Wait()
	if err != nil {
		return scanResult{}, err
	}
	close(scanResults)
	scanResultsClosed = true

	<-received

	return finalScanResult, nil
}

// Log about the first few files in the cache dir that are ignored, and count
// all of them.
const maxIgnoredFileLogs = 20

func (c *diskCache) ignoreFile(filePath string, reason string) {
	n := c.numIgnoredFiles.Add(1)
	if n <= maxIgnoredFileLogs {
		log.Printf("Warning: ignoring %q in cache dir: %s", filePath, reason)
	}
	if n == maxIgnoredFileLogs {
		log.Printf("Warning: not logging about more ignored files")
	}
}

// removeStaleTempfile removes a tempfile that was left behind by a previous
// bazel-remote process, eg because it was killed while writing the file.
// Tempfiles of the current process are left alone, they can exist if the
// cache dir is scanned while serving requests.
func (c *diskCache) removeStaleTempfile(filePath string, info os.FileInfo) {
	if !info.ModTime().Before(c.startTime) {
		return
	}

	err := os.Remove(filePath)
	if err != nil && !os.IsNotExist(err) {
		log.Printf("Warning: failed to remove stale tempfile %q: %v", filePath, err)
		return
	}

	c.numRemovedTempfiles.Add(1)
}

// initLRU sets up an empty LRU index, which must be done before files are
// loaded and before requests are served.
func (c *diskCache) initLRU(maxSizeBytes int64, cc CacheConfig) {
	// The eviction callback deletes the file from disk.
	// This function is only called while the lock is not held
	// by the current goroutine.
	onEvict := func(key string, value lruItem) {
		f := c.getElementPath(key, value)
		c.removeFile(f)
	}

	c.lru = NewSizedLRU(maxSizeBytes, onEvict, 0)

	log.Printf("Will evict at max size: %.2f GB", bytesToGigaBytes(maxSizeBytes))

	// Reject writes rather than filling the disk, if evictions cannot
	// keep up despite the backpressure below.
	c.lru.maxSizeHardLimit = cc.maxSizeHardLimit
	if c.lru.maxSizeHardLimit <= 0 {
		// Leave room for the eviction backlog and for blobs that are
		// being written concurrently.
		c.lru.maxSizeHardLimit = maxSizeBytes + max(maxSizeBytes/20, minHardLimitMargin)
	}
	log.Printf("Will reject requests at hard limit: %.2f GB",
		bytesToGigaBytes(c.lru.maxSizeHardLimit))

	// Delay writes when more than 2% of the cache is waiting to be removed.
	c.evictionBacklogLimit = max(maxSizeBytes/50, minEvictionBacklogLimit)

	idleTrimPercent := int64(cc.idleTrimTargetPercent)
	if idleTrimPercent == 0 {
		idleTrimPercent = defaultIdleTrimTargetPercent
	}
	if idleTrimPercent < 100 {
		c.idleTrimTarget = maxSizeBytes / 100 * idleTrimPercent
		log.Printf("Will trim the cache to %d%% of max size when idle", idleTrimPercent)
	}

	// Start one single goroutine running in background, continuously
	// waiting for files to be removed and removing them. Benchmarks on
	// Linux with the XFS file system have surprisingly shown that removal
	// sequentially with a single goroutine is much faster than starting
	// separate go routines for each file and removing them in parallel
	// despite SSDs with high IOPS performance. Benchmarks have also shown
	// that the single background goroutine is still slightly faster even
	// if the parallel goroutines would be serialized with a semaphore.
	// Sequentially evicting all files helps ensure that Go's default
	// limit of 10,000 operating system threads is not reached. Otherwise,
	// the number of concurrent removals could explode when a large new
	// file suddenly evicts thousands of old small files.
	evictionWorkers := cc.evictionWorkers
	if evictionWorkers <= 0 {
		evictionWorkers = defaultEvictionWorkers()
	}
	log.Printf("Removing evicted files with %d goroutines", evictionWorkers)
	for i := 0; i < evictionWorkers; i++ {
		go c.lru.performQueuedEvictionsContinuously()
	}
}

// See WithIdleTrimTargetPercent.
const defaultIdleTrimTargetPercent = 90

// The smallest margin between the max size and the default hard limit.
const minHardLimitMargin = 64 * 1024 * 1024

// The eviction backlog limit for small caches, writes never wait if the
// backlog is smaller than this.
const minEvictionBacklogLimit = 4 * 1024 * 1024

func (c *diskCache) startIdleTrimming() {
	if c.idleTrimTarget > 0 {
		go c.trimWhenIdle()
	}
}

func defaultEvictionWorkers() int {
	if runtime.GOOS == "darwin" {
		// On APFS, a single goroutine could not keep up with ~5000
		// writes/s from 1000 clients, and disk usage grew to 2.8x
		// the max size. 4 goroutines kept it within ~6%.
		return 4
	}

	// Benchmarks on Linux with XFS showed that a single goroutine is
	// fastest. Keep that until benchmarked under write load.
	return 1
}

// The number of files to add to the index each time the lock is acquired
// while loading, to avoid blocking requests for long.
const loadBatchSize = 4096

// loadExistingFiles lists all files in the cache directory, and adds them to the
// LRU index so that they can be served. Files are sorted by access time first,
// so that the eviction behavior is preserved across server restarts.
//
// This may run while requests are being served. If waitForEvictions is
// true, wait for the files that did not fit in the cache to be removed.
func (c *diskCache) loadExistingFiles(waitForEvictions bool) error {
	start := time.Now()
	log.Printf("Loading existing files in %s.\n", c.dir)

	result, err := c.scanDir()
	if err != nil {
		log.Printf("Failed to scan cache dir: %s", err.Error())
		return err
	}

	if n := c.numIgnoredFiles.Load(); n > 0 {
		log.Printf("Warning: ignored %d unexpected files/directories in the cache dir", n)
	}
	if n := c.numRemovedTempfiles.Load(); n > 0 {
		log.Printf("Removed %d stale tempfiles from the cache dir", n)
	}

	log.Println("Sorting cache files by atime.")
	sort.Sort(result)

	log.Println("Building LRU index.")

	// Add the most recently used files first, the least recently used
	// files are added to the back of the LRU list.
	numLoaded := 0
	for i := len(result.item) - 1; i >= 0; {
		c.mu.Lock()
		for end := i - loadBatchSize; i >= 0 && i > end; i-- {
			if c.lru.addLoaded(result.metadata[i].lookupKey, *result.item[i]) {
				numLoaded++
			}
		}
		c.mu.Unlock()
	}

	c.mu.Lock()
	c.lru.finishLoading()
	c.mu.Unlock()

	log.Printf("Loaded %d of %d cache files in %s.", numLoaded, len(result.item),
		time.Since(start).Round(time.Millisecond))

	if waitForEvictions && c.lru.queuedEvictionsSize.Load() > 0 {
		// We were either restarted with a lower cache size, or there is still
		// a backlog of blobs to be removed. Wait for them to be removed before
		// accepting connections, to avoid confusing error logs.

		log.Println("Waiting for blob eviction backlog to complete.")

		for c.lru.queuedEvictionsSize.Load() > 0 {
			time.Sleep(200 * time.Millisecond)
		}

		log.Println("Finished waiting for blob evictions.")
	}

	log.Println("Finished loading disk cache files.")

	return nil
}

func defaultDiskWriteConcurrency() int64 {
	if runtime.GOOS == "darwin" {
		return 16
	}

	// Not benchmarked on other platforms yet, keep the historic value.
	return 5000
}

func bytesToGigaBytes(bytes int64) float64 {
	return float64(bytes) / (1024.0 * 1024.0 * 1024.0)
}
