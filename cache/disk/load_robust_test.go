package disk

import (
	"bytes"
	"context"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/buchgr/bazel-remote/v2/cache"
	testutils "github.com/buchgr/bazel-remote/v2/utils"
	"github.com/buchgr/bazel-remote/v2/utils/tempfile"
)

// writeRawFile writes a raw.v2 cache file for hash with the given random
// string, and sets its atime and mtime to ts.
func writeRawFile(t *testing.T, cacheDir string, hash string, random string, data []byte, ts time.Time) string {
	t.Helper()
	fp := path.Join(cacheDir, "raw.v2", hash[:2], hash+"-"+random)
	ensureDirExists(path.Dir(fp), t)
	err := os.WriteFile(fp, data, 0664)
	if err != nil {
		t.Fatal(err)
	}
	err = os.Chtimes(fp, ts, ts)
	if err != nil {
		t.Fatal(err)
	}
	return fp
}

func writeFile(t *testing.T, fp string, data []byte) {
	t.Helper()
	ensureDirExists(path.Dir(fp), t)
	err := os.WriteFile(fp, data, 0664)
	if err != nil {
		t.Fatal(err)
	}
}

func fileExists(t *testing.T, fp string) bool {
	t.Helper()
	_, err := os.Lstat(fp)
	if err == nil {
		return true
	}
	if os.IsNotExist(err) {
		return false
	}
	t.Fatal(err)
	return false
}

func getRaw(t *testing.T, c Cache, hash string) []byte {
	t.Helper()
	rc, _, err := c.Get(context.Background(), cache.RAW, hash, -1, 0)
	if err != nil {
		t.Fatal(err)
	}
	if rc == nil {
		return nil
	}
	defer func() { _ = rc.Close() }()
	data, err := io.ReadAll(rc)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func waitForEvictions(t *testing.T, c *diskCache) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for c.lru.queuedEvictionsSize.Load() > 0 {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for evictions")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Unexpected files and directories, for example the ones macOS creates,
// must not prevent the cache from starting.
func TestLoadIgnoresUnexpectedFiles(t *testing.T) {
	cacheDir := testutils.TempDir(t)
	defer func() { _ = os.RemoveAll(cacheDir) }()

	data, hash := testutils.RandomDataAndHash(100)
	writeRawFile(t, cacheDir, hash, "123456789", data, time.Now())

	junk := []string{
		"some-file",
		".Spotlight-V100/Store-V2/foo",
		".fseventsd/fseventsd-uuid",
		"ac.v2/not-a-hex-dir/foo",
		"ac.v2/._ab",
		"raw.v2/" + hash[:2] + "/._" + hash + "-123456789",
		"raw.v2/" + hash[:2] + "/notes.txt",
		"cas.v2/12/subdir/foo",
		"cas.v2/12/" + hash + "-0-123", // Zero size is not valid.
	}
	for _, j := range junk {
		writeFile(t, path.Join(cacheDir, j), []byte("junk"))
	}

	c, err := New(cacheDir, 1024*1024, WithAccessLogger(testutils.NewSilentLogger()))
	if err != nil {
		t.Fatal("expected the cache to start despite unexpected files, got:", err)
	}

	_, _, numItems, _ := c.Stats()
	if numItems != 1 {
		t.Fatalf("expected 1 item in the cache, found %d", numItems)
	}

	if got := getRaw(t, c, hash); !bytes.Equal(got, data) {
		t.Fatal("unexpected data for the valid cache file")
	}

	// We leave files that are not ours alone.
	for _, j := range junk {
		if !fileExists(t, path.Join(cacheDir, j)) {
			t.Errorf("expected %q to be left alone", j)
		}
	}
}

// Tempfiles left behind by a previous process (eg killed while writing)
// must be removed, and not be loaded as cache entries.
func TestLoadRemovesStaleTempfiles(t *testing.T) {
	cacheDir := testutils.TempDir(t)
	defer func() { _ = os.RemoveAll(cacheDir) }()

	_, hash := testutils.RandomDataAndHash(100)
	stale := path.Join(cacheDir, "raw.v2", hash[:2], hash+"-123456789"+tempfile.Suffix)
	writeFile(t, stale, []byte("partial"))
	old := time.Now().Add(-time.Hour)
	if err := os.Chtimes(stale, old, old); err != nil {
		t.Fatal(err)
	}

	// A tempfile that is newer than the process could be in use by a
	// request that is being served while loading in the background.
	current := path.Join(cacheDir, "raw.v2", hash[:2], hash+"-987654321"+tempfile.Suffix)
	writeFile(t, current, []byte("in progress"))
	future := time.Now().Add(time.Hour)
	if err := os.Chtimes(current, future, future); err != nil {
		t.Fatal(err)
	}

	c, err := New(cacheDir, 1024*1024, WithAccessLogger(testutils.NewSilentLogger()))
	if err != nil {
		t.Fatal(err)
	}

	_, _, numItems, _ := c.Stats()
	if numItems != 0 {
		t.Fatalf("expected tempfiles not to be loaded, found %d items", numItems)
	}
	if fileExists(t, stale) {
		t.Error("expected stale tempfile to be removed")
	}
	if !fileExists(t, current) {
		t.Error("expected current tempfile to be left alone")
	}
}

// A file that is larger than the cache used to make startup fail, because
// it was removed using the wrong path.
func TestLoadFileLargerThanMaxSize(t *testing.T) {
	cacheDir := testutils.TempDir(t)
	defer func() { _ = os.RemoveAll(cacheDir) }()

	data, hash := testutils.RandomDataAndHash(3 * BlockSize)
	fp := writeRawFile(t, cacheDir, hash, "123456789", data, time.Now())

	ci, err := New(cacheDir, 2*BlockSize, WithAccessLogger(testutils.NewSilentLogger()))
	if err != nil {
		t.Fatal(err)
	}
	c := ci.(*diskCache)
	waitForEvictions(t, c)

	if c.lru.Len() != 0 {
		t.Fatalf("expected an empty cache, found %d items", c.lru.Len())
	}
	if fileExists(t, fp) {
		t.Error("expected the too large file to be removed")
	}
}

// When the files on disk do not fit in the cache, the least recently used
// ones are removed, and the LRU order is preserved.
func TestLoadKeepsMostRecentlyUsed(t *testing.T) {
	for _, background := range []bool{false, true} {
		t.Run(map[bool]string{false: "foreground", true: "background"}[background], func(t *testing.T) {
			cacheDir := testutils.TempDir(t)
			defer func() { _ = os.RemoveAll(cacheDir) }()

			now := time.Now().Add(-time.Hour)
			var hashes, files []string
			for i := 0; i < 4; i++ {
				data, hash := testutils.RandomDataAndHash(BlockSize)
				hashes = append(hashes, hash)
				files = append(files, writeRawFile(t, cacheDir, hash, "123456789", data,
					now.Add(time.Duration(i)*time.Minute)))
			}

			ci, err := New(cacheDir, 3*BlockSize, WithAccessLogger(testutils.NewSilentLogger()),
				WithLoadInBackground(background))
			if err != nil {
				t.Fatal(err)
			}
			c := ci.(*diskCache)
			waitForItems(t, c, 3)
			waitForEvictions(t, c)

			if fileExists(t, files[0]) {
				t.Error("expected the least recently used file to be removed")
			}
			for i := 1; i < 4; i++ {
				if !fileExists(t, files[i]) {
					t.Errorf("expected file %d to be kept", i)
				}
			}

			// The LRU list must be ordered from most to least recently used.
			c.mu.Lock()
			key, _, _ := c.lru.getTailItem()
			c.mu.Unlock()
			if key != "raw/"+hashes[1] {
				t.Errorf("expected the oldest remaining item at the back of the LRU, found %s", key)
			}
		})
	}
}

// If there are several files for the same key, only the most recent is kept.
func TestLoadDuplicateKeys(t *testing.T) {
	cacheDir := testutils.TempDir(t)
	defer func() { _ = os.RemoveAll(cacheDir) }()

	_, hash := testutils.RandomDataAndHash(10)
	now := time.Now().Add(-time.Hour)
	older := writeRawFile(t, cacheDir, hash, "111111111", []byte("older"), now)
	newer := writeRawFile(t, cacheDir, hash, "222222222", []byte("newer"), now.Add(time.Minute))

	ci, err := New(cacheDir, 1024*1024, WithAccessLogger(testutils.NewSilentLogger()))
	if err != nil {
		t.Fatal(err)
	}
	c := ci.(*diskCache)
	waitForEvictions(t, c)

	if got := getRaw(t, c, hash); string(got) != "newer" {
		t.Fatalf("expected the newer file to be served, got %q", got)
	}
	if fileExists(t, older) {
		t.Error("expected the older duplicate to be removed")
	}
	if !fileExists(t, newer) {
		t.Error("expected the newer file to be kept")
	}
}

func waitForItems(t *testing.T, c *diskCache, n int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		_, _, numItems, _ := c.Stats()
		if numItems == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %d items, found %d", n, numItems)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Requests can be served while loading in the background, and blobs written
// meanwhile take precedence over older files for the same key.
func TestLoadInBackgroundWithConcurrentPuts(t *testing.T) {
	cacheDir := testutils.TempDir(t)
	defer func() { _ = os.RemoveAll(cacheDir) }()

	const numFiles = 3 * loadBatchSize
	old := time.Now().Add(-time.Hour)
	var hashes []string
	for i := 0; i < numFiles; i++ {
		data, hash := testutils.RandomDataAndHash(16)
		writeRawFile(t, cacheDir, hash, "123456789", data, old)
		hashes = append(hashes, hash)
	}
	oldFile := path.Join(cacheDir, "raw.v2", hashes[0][:2], hashes[0]+"-123456789")

	ci, err := New(cacheDir, 1024*1024*1024, WithAccessLogger(testutils.NewSilentLogger()),
		WithLoadInBackground(true), WithFsync(false))
	if err != nil {
		t.Fatal(err)
	}
	c := ci.(*diskCache)

	// Overwrite an existing key, and add a new one, possibly before the
	// existing files have been loaded.
	newData := []byte("new data")
	err = c.Put(context.Background(), cache.RAW, hashes[0], int64(len(newData)), bytes.NewReader(newData))
	if err != nil {
		t.Fatal(err)
	}
	data, hash := testutils.RandomDataAndHash(16)
	err = c.Put(context.Background(), cache.RAW, hash, int64(len(data)), bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}

	waitForItems(t, c, numFiles+1)
	waitForEvictions(t, c)

	if got := getRaw(t, c, hashes[0]); !bytes.Equal(got, newData) {
		t.Fatalf("expected the new data to be served, got %q", got)
	}
	if got := getRaw(t, c, hash); !bytes.Equal(got, data) {
		t.Fatal("unexpected data for the new blob")
	}
	if fileExists(t, oldFile) {
		t.Error("expected the old file for the overwritten key to be removed")
	}

	// Every file on disk is tracked by the index, nothing leaks.
	numFilesOnDisk := 0
	err = filepath.WalkDir(cacheDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() {
			numFilesOnDisk++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if numFilesOnDisk != numFiles+1 {
		t.Errorf("expected %d files on disk, found %d", numFiles+1, numFilesOnDisk)
	}
}

// Committed blobs are renamed from their tempfile, and no tempfiles are
// left behind, with or without fsync.
func TestPutLeavesNoTempfiles(t *testing.T) {
	for _, fsync := range []bool{true, false} {
		cacheDir := testutils.TempDir(t)
		defer func() { _ = os.RemoveAll(cacheDir) }()

		c, err := New(cacheDir, 1024*1024, WithAccessLogger(testutils.NewSilentLogger()),
			WithFsync(fsync))
		if err != nil {
			t.Fatal(err)
		}

		casData, casHash := testutils.RandomDataAndHash(1000)
		err = c.Put(context.Background(), cache.CAS, casHash, int64(len(casData)), bytes.NewReader(casData))
		if err != nil {
			t.Fatal(err)
		}
		rawData, rawHash := testutils.RandomDataAndHash(1000)
		err = c.Put(context.Background(), cache.RAW, rawHash, int64(len(rawData)), bytes.NewReader(rawData))
		if err != nil {
			t.Fatal(err)
		}

		// A failed Put must not leave anything behind either.
		_, badHash := testutils.RandomDataAndHash(1000)
		err = c.Put(context.Background(), cache.CAS, badHash, int64(len(casData)), bytes.NewReader(casData))
		if err == nil {
			t.Fatal("expected Put with the wrong hash to fail")
		}

		err = filepath.WalkDir(cacheDir, func(p string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if strings.HasSuffix(p, tempfile.Suffix) {
				t.Errorf("found tempfile %q", p)
			}
			if strings.Contains(p, badHash) {
				t.Errorf("found file for failed Put %q", p)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}

		rc, _, err := c.Get(context.Background(), cache.CAS, casHash, int64(len(casData)), 0)
		if err != nil || rc == nil {
			t.Fatal("expected CAS blob to be found", err)
		}
		got, _ := io.ReadAll(rc)
		_ = rc.Close()
		if !bytes.Equal(got, casData) {
			t.Fatal("unexpected CAS data")
		}
		if got := getRaw(t, c, rawHash); !bytes.Equal(got, rawData) {
			t.Fatal("unexpected raw data")
		}
	}
}

// stalledReader returns its data in two parts, and blocks before the
// second part until released, like a slow client.
type stalledReader struct {
	data    []byte
	off     int
	release chan struct{}
}

func (r *stalledReader) Read(p []byte) (int, error) {
	if r.off >= len(r.data) {
		return 0, io.EOF
	}
	if r.off > 0 {
		<-r.release
	}
	end := len(r.data)
	if r.off == 0 {
		end = len(r.data) / 2
	}
	n := copy(p, r.data[r.off:end])
	r.off += n
	return n, nil
}

// A slow client sending a small blob must not hold on to the disk write
// semaphore, which would block all other writes.
func TestSlowClientDoesNotBlockWrites(t *testing.T) {
	cacheDir := testutils.TempDir(t)
	defer func() { _ = os.RemoveAll(cacheDir) }()

	c, err := New(cacheDir, 1024*1024, WithAccessLogger(testutils.NewSilentLogger()),
		WithDiskWriteConcurrency(1))
	if err != nil {
		t.Fatal(err)
	}

	slowData, slowHash := testutils.RandomDataAndHash(1000)
	slow := &stalledReader{data: slowData, release: make(chan struct{})}
	slowDone := make(chan error, 1)
	go func() {
		slowDone <- c.Put(context.Background(), cache.RAW, slowHash, int64(len(slowData)), slow)
	}()

	// Give the slow Put time to start reading.
	time.Sleep(100 * time.Millisecond)

	fastDone := make(chan error, 1)
	fastData, fastHash := testutils.RandomDataAndHash(1000)
	go func() {
		fastDone <- c.Put(context.Background(), cache.RAW, fastHash, int64(len(fastData)), bytes.NewReader(fastData))
	}()

	select {
	case err := <-fastDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a slow client blocked another write")
	}

	close(slow.release)
	if err := <-slowDone; err != nil {
		t.Fatal(err)
	}
	if got := getRaw(t, c, slowHash); !bytes.Equal(got, slowData) {
		t.Fatal("unexpected data for the slow blob")
	}
}

// A client that sends less or more data than announced is rejected.
func TestPutBufferedSizeMismatch(t *testing.T) {
	cacheDir := testutils.TempDir(t)
	defer func() { _ = os.RemoveAll(cacheDir) }()

	c, err := New(cacheDir, 1024*1024, WithAccessLogger(testutils.NewSilentLogger()))
	if err != nil {
		t.Fatal(err)
	}

	data, hash := testutils.RandomDataAndHash(1000)
	for _, size := range []int64{999, 1001} {
		err = c.Put(context.Background(), cache.RAW, hash, size, bytes.NewReader(data))
		if err == nil {
			t.Errorf("expected Put with size %d for %d bytes to fail", size, len(data))
		}
	}
	if got := getRaw(t, c, hash); got != nil {
		t.Error("expected no blob to be stored")
	}
}
