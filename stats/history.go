package stats

import (
	"encoding/json"
	"log"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
)

// Sample holds the values of all series at one point in time. Counters are
// cumulative since the server started (they restart at zero when it
// restarts), gauges are current values. Zero values are omitted.
type Sample struct {
	Time   int64              `json:"t"` // Unix seconds.
	Values map[string]float64 `json:"v"`
}

// Series keys. Keys with a "|" are followed by label values.
const (
	keyRequests  = "req"   // req|client|kind|method|result, counter.
	keyBytes     = "bytes" // bytes|client|direction, counter.
	keyLatency   = "lat"   // lat|method|p50, lat|method|p99 in seconds over the last interval, gauge.
	keyCacheSize = "cache_size_bytes"
	keyCacheMax  = "cache_max_bytes"
	keyItems     = "cache_items"
	keyEvicted   = "evicted_bytes" // Counter.
	keyBacklog   = "eviction_backlog_bytes"
	keyWaits     = "backpressure_waits" // Counter.
	keyFsFree    = "fs_free_bytes"
	keyFsTotal   = "fs_total_bytes"
	keyRSS       = "rss_bytes"
	keyFDs       = "open_fds"
	keyGoroutine = "goroutines"
	keyUptime    = "uptime_seconds"
)

// Metrics from other packages, read from the default prometheus registry.
var gathered = map[string]string{
	"bazel_remote_disk_cache_evicted_bytes_total":      keyEvicted,
	"bazel_remote_disk_cache_eviction_backlog_bytes":   keyBacklog,
	"bazel_remote_disk_cache_backpressure_waits_total": keyWaits,
	"process_resident_memory_bytes":                    keyRSS,
	"process_open_fds":                                 keyFDs,
	"go_goroutines":                                    keyGoroutine,
	"bazel_remote_http_cache_requests_total":           keyRequests,
	"bazel_remote_http_cache_bytes_total":              keyBytes,
	"bazel_remote_http_cache_request_duration_seconds": keyLatency,
}

// HistoryOptions configure a History.
type HistoryOptions struct {
	// The cache directory, to report free disk space.
	Dir string
	// The configured maximum cache size.
	MaxSize int64
	// Returns the current size and number of items of the cache.
	CacheStats func() (sizeBytes int64, items int)

	// Where to keep the history across restarts. Empty keeps it in
	// memory only.
	File string

	// Defaults: every minute, for 7 days.
	Interval  time.Duration
	Retention time.Duration

	Gatherer prometheus.Gatherer
}

// History samples the state of the server periodically.
type History struct {
	opts  HistoryOptions
	start time.Time

	mu      sync.Mutex
	samples []Sample
	// Histogram bucket counts at the previous sample, per method.
	prevLatency map[string][]uint64
}

// NewHistory returns a History. Call Start to begin sampling.
func NewHistory(opts HistoryOptions) *History {
	if opts.Interval <= 0 {
		opts.Interval = time.Minute
	}
	if opts.Retention <= 0 {
		opts.Retention = 7 * 24 * time.Hour
	}
	if opts.Gatherer == nil {
		opts.Gatherer = prometheus.DefaultGatherer
	}
	return &History{opts: opts, start: time.Now(), prevLatency: map[string][]uint64{}}
}

// Start loads the saved history, if any, and samples in the background.
func (h *History) Start() {
	h.load()
	h.record()
	go func() {
		ticker := time.NewTicker(h.opts.Interval)
		defer ticker.Stop()
		lastSave := time.Now()
		for range ticker.C {
			h.record()
			if time.Since(lastSave) >= 5*time.Minute {
				h.Save()
				lastSave = time.Now()
			}
		}
	}()
}

func (h *History) maxSamples() int {
	return int(h.opts.Retention/h.opts.Interval) + 1
}

func (h *History) record() {
	s := h.collect(time.Now())
	h.mu.Lock()
	defer h.mu.Unlock()
	h.samples = append(h.samples, s)
	if over := len(h.samples) - h.maxSamples(); over > 0 {
		h.samples = append(h.samples[:0:0], h.samples[over:]...)
	}
}

func (h *History) collect(now time.Time) Sample {
	v := map[string]float64{}
	set := func(k string, x float64) {
		if x != 0 && !math.IsNaN(x) && !math.IsInf(x, 0) {
			v[k] = x
		}
	}

	set(keyUptime, now.Sub(h.start).Seconds())
	set(keyCacheMax, float64(h.opts.MaxSize))
	if h.opts.CacheStats != nil {
		size, items := h.opts.CacheStats()
		set(keyCacheSize, float64(size))
		set(keyItems, float64(items))
	}
	if h.opts.Dir != "" {
		if free, total, err := diskSpace(h.opts.Dir); err == nil {
			set(keyFsFree, float64(free))
			set(keyFsTotal, float64(total))
		}
	}

	families, err := h.opts.Gatherer.Gather()
	if err != nil {
		log.Printf("stats: failed to gather metrics: %v", err)
	}
	for _, mf := range families {
		key, ok := gathered[mf.GetName()]
		if !ok {
			continue
		}
		for _, m := range mf.GetMetric() {
			switch key {
			case keyRequests:
				set(key+"|"+labels(m, "client", "kind", "method", "result"), m.GetCounter().GetValue())
			case keyBytes:
				set(key+"|"+labels(m, "client", "direction"), m.GetCounter().GetValue())
			case keyLatency:
				h.latency(set, labels(m, "method"), m.GetHistogram())
			default:
				set(key, v[key]+value(m))
			}
		}
	}

	return Sample{Time: now.Unix(), Values: v}
}

func value(m *dto.Metric) float64 {
	switch {
	case m.Counter != nil:
		return m.Counter.GetValue()
	case m.Gauge != nil:
		return m.Gauge.GetValue()
	case m.Untyped != nil:
		return m.Untyped.GetValue()
	}
	return 0
}

func labels(m *dto.Metric, names ...string) string {
	vals := make([]string, len(names))
	for i, n := range names {
		for _, lp := range m.GetLabel() {
			if lp.GetName() == n {
				vals[i] = lp.GetValue()
			}
		}
	}
	return strings.Join(vals, "|")
}

// latency records the 50th and 99th percentile of the requests observed
// since the previous sample.
func (h *History) latency(set func(string, float64), method string, hist *dto.Histogram) {
	buckets := hist.GetBucket()
	counts := make([]uint64, len(buckets))
	for i, b := range buckets {
		counts[i] = b.GetCumulativeCount()
	}

	h.mu.Lock()
	prev := h.prevLatency[method]
	h.prevLatency[method] = counts
	h.mu.Unlock()

	delta := make([]float64, len(counts))
	for i := range counts {
		d := counts[i]
		if len(prev) == len(counts) && prev[i] <= counts[i] {
			d -= prev[i]
		}
		delta[i] = float64(d)
	}
	total := delta[len(delta)-1]
	if total == 0 {
		return
	}
	prefix := keyLatency + "|" + method + "|"
	set(prefix+"p50", quantile(0.5, buckets, delta, total))
	set(prefix+"p99", quantile(0.99, buckets, delta, total))
}

// quantile interpolates linearly within the bucket containing q, like
// prometheus' histogram_quantile.
func quantile(q float64, buckets []*dto.Bucket, cumulative []float64, total float64) float64 {
	rank := q * total
	lower, prevCount := 0.0, 0.0
	for i, b := range buckets {
		if cumulative[i] >= rank {
			upper := b.GetUpperBound()
			if cumulative[i] == prevCount {
				return upper
			}
			return lower + (upper-lower)*(rank-prevCount)/(cumulative[i]-prevCount)
		}
		lower, prevCount = b.GetUpperBound(), cumulative[i]
	}
	// Above the highest bucket.
	return buckets[len(buckets)-1].GetUpperBound()
}

// Samples returns the samples of the last d, reduced to at most maxPoints by
// keeping the last sample of each period, and the highest value of gauges
// that show peaks (latency, eviction backlog).
func (h *History) Samples(d time.Duration, maxPoints int) []Sample {
	h.mu.Lock()
	since := time.Now().Add(-d).Unix()
	i := sort.Search(len(h.samples), func(i int) bool { return h.samples[i].Time >= since })
	samples := h.samples[i:]
	h.mu.Unlock()

	if maxPoints <= 0 || len(samples) <= maxPoints {
		return append([]Sample(nil), samples...)
	}

	step := int(math.Ceil(float64(len(samples)) / float64(maxPoints)))
	out := make([]Sample, 0, maxPoints)
	for start := 0; start < len(samples); start += step {
		end := min(start+step, len(samples))
		last := samples[end-1]
		merged := Sample{Time: last.Time, Values: make(map[string]float64, len(last.Values))}
		for k, x := range last.Values {
			merged.Values[k] = x
		}
		for _, s := range samples[start : end-1] {
			for k, x := range s.Values {
				if isPeakGauge(k) && x > merged.Values[k] {
					merged.Values[k] = x
				}
			}
		}
		out = append(out, merged)
	}
	return out
}

func isPeakGauge(key string) bool {
	return strings.HasPrefix(key, keyLatency+"|") || key == keyBacklog
}

type savedHistory struct {
	Interval int64    `json:"interval_seconds"`
	Samples  []Sample `json:"samples"`
}

// Save writes the history to the file, if one is configured.
func (h *History) Save() {
	if h.opts.File == "" {
		return
	}
	h.mu.Lock()
	data, err := json.Marshal(savedHistory{
		Interval: int64(h.opts.Interval / time.Second),
		Samples:  h.samples,
	})
	h.mu.Unlock()
	if err != nil {
		log.Printf("stats: failed to save history: %v", err)
		return
	}

	tmp := h.opts.File + ".tmp"
	if err := os.MkdirAll(filepath.Dir(h.opts.File), 0o755); err == nil {
		err = os.WriteFile(tmp, data, 0o644)
		if err == nil {
			err = os.Rename(tmp, h.opts.File)
		}
	}
	if err != nil {
		log.Printf("stats: failed to save history: %v", err)
	}
}

func (h *History) load() {
	if h.opts.File == "" {
		return
	}
	data, err := os.ReadFile(h.opts.File)
	if os.IsNotExist(err) {
		return
	}
	var saved savedHistory
	if err == nil {
		err = json.Unmarshal(data, &saved)
	}
	if err != nil {
		// Only statistics are lost, start over.
		log.Printf("stats: ignoring unreadable history %s: %v", h.opts.File, err)
		return
	}

	since := time.Now().Add(-h.opts.Retention).Unix()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, s := range saved.Samples {
		if s.Time >= since && s.Values != nil {
			h.samples = append(h.samples, s)
		}
	}
	if over := len(h.samples) - h.maxSamples(); over > 0 {
		h.samples = h.samples[over:]
	}
	log.Printf("stats: loaded %d samples of history from %s", len(h.samples), h.opts.File)
}
