package disk

import (
	"fmt"
	"log"

	"github.com/buchgr/bazel-remote/v2/cache"
	"github.com/buchgr/bazel-remote/v2/cache/disk/casblob"
	"github.com/buchgr/bazel-remote/v2/cache/disk/zstdimpl"

	"github.com/prometheus/client_golang/prometheus"
)

type Option func(*CacheConfig) error

type CacheConfig struct {
	diskCache        *diskCache        // Assumed to be non-nil.
	metrics          *metricsDecorator // May be nil.
	maxSizeHardLimit int64
	loadInBackground bool

	diskWriteConcurrency int64

	evictionWorkers       int
	idleTrimTargetPercent int
}

func WithStorageMode(mode string) Option {
	return func(c *CacheConfig) error {
		switch mode {
		case "zstd":
			c.diskCache.storageMode = casblob.Zstandard
			return nil
		case "uncompressed":
			c.diskCache.storageMode = casblob.Identity
			return nil
		default:
			return fmt.Errorf("unsupported storage mode: %s", mode)
		}
	}
}

func WithZstdImplementation(impl string) Option {
	return func(c *CacheConfig) error {
		var err error
		c.diskCache.zstd, err = zstdimpl.Get(impl)
		return err
	}
}

func WithMaxBlobSize(size int64) Option {
	return func(c *CacheConfig) error {
		if size <= 0 {
			return fmt.Errorf("invalid MaxBlobSize: %d", size)
		}

		c.diskCache.maxBlobSize = size
		return nil
	}
}

func WithProxyBackend(proxy cache.Proxy) Option {
	return func(c *CacheConfig) error {
		if c.diskCache.proxy != nil && proxy != nil {
			return fmt.Errorf("proxy backends may be set only once")
		}

		if proxy != nil {
			c.diskCache.proxy = proxy
			c.diskCache.spawnContainsQueueWorkers()
		}

		return nil
	}
}

func WithProxyMaxBlobSize(maxProxyBlobSize int64) Option {
	return func(c *CacheConfig) error {
		if maxProxyBlobSize <= 0 {
			return fmt.Errorf("invalid MaxProxyBlobSize: %d", maxProxyBlobSize)
		}

		c.diskCache.maxProxyBlobSize = maxProxyBlobSize
		return nil
	}
}

func WithAccessLogger(logger *log.Logger) Option {
	return func(c *CacheConfig) error {
		c.diskCache.accessLogger = logger
		return nil
	}
}

func WithEndpointMetrics() Option {
	return func(c *CacheConfig) error {
		if c.metrics != nil {
			return fmt.Errorf("WithEndpointMetrics specified multiple times")
		}

		c.metrics = &metricsDecorator{
			counter: prometheus.NewCounterVec(prometheus.CounterOpts{
				Name: "bazel_remote_incoming_requests_total",
				Help: "The number of incoming cache requests",
			},
				[]string{"method", "kind", "status"}),
		}

		c.metrics.counter.WithLabelValues("get", "cas", "hit").Add(0)
		c.metrics.counter.WithLabelValues("get", "cas", "miss").Add(0)
		c.metrics.counter.WithLabelValues("contains", "cas", "hit").Add(0)
		c.metrics.counter.WithLabelValues("contains", "cas", "miss").Add(0)
		c.metrics.counter.WithLabelValues("get", "ac", "hit").Add(0)
		c.metrics.counter.WithLabelValues("get", "ac", "miss").Add(0)

		return nil
	}
}

func WithMaxSizeHardLimit(maxSizeHardLimit int64) Option {
	return func(cc *CacheConfig) error {
		cc.maxSizeHardLimit = maxSizeHardLimit
		return nil
	}
}

// WithFsync controls whether blobs are synced to disk (fsync) before they
// are added to the cache. The default is true. Disabling it can speed up
// writes considerably, in particular on macOS where Go implements fsync
// with F_FULLFSYNC. Without fsync, blobs written shortly before a power
// loss or kernel crash may be lost or corrupted. A crash of bazel-remote
// itself does not lose data either way.
func WithFsync(fsync bool) Option {
	return func(c *CacheConfig) error {
		c.diskCache.fsync = fsync
		return nil
	}
}

// WithLoadInBackground makes New return before the existing files in the
// cache directory have been added to the index. Requests are served
// meanwhile, and files that have not been loaded yet are cache misses.
func WithLoadInBackground(background bool) Option {
	return func(c *CacheConfig) error {
		c.loadInBackground = background
		return nil
	}
}

// WithDiskWriteConcurrency limits the number of blobs that are written to
// disk at the same time. Values <= 0 mean a platform specific default.
func WithDiskWriteConcurrency(n int64) Option {
	return func(c *CacheConfig) error {
		c.diskWriteConcurrency = n
		return nil
	}
}

// WithEvictionWorkers sets the number of goroutines that remove evicted
// files. Values <= 0 mean a platform specific default.
func WithEvictionWorkers(n int) Option {
	return func(c *CacheConfig) error {
		c.evictionWorkers = n
		return nil
	}
}

// WithIdleTrimTargetPercent makes the cache evict items while it is idle,
// until its size is at most this percentage of the max size. This leaves
// room for bursts of writes that then do not need to wait for evictions.
// 0 means the default (90), 100 disables trimming.
func WithIdleTrimTargetPercent(percent int) Option {
	return func(c *CacheConfig) error {
		if percent < 0 || percent > 100 {
			return fmt.Errorf("invalid idle trim target percentage: %d", percent)
		}
		c.idleTrimTargetPercent = percent
		return nil
	}
}
