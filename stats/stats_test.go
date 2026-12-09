package stats

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func TestClientOf(t *testing.T) {
	for ua, want := range map[string]string{
		"xcode-cas-proxy/1":          ClientXcode,
		"ccache/4.10":                ClientCcache,
		"cpp-httplib/0.14.1":         ClientCcache,
		"bazel/7.1.0":                ClientBazel,
		"curl/8.4.0":                 ClientOther,
		"":                           ClientOther,
		"Mozilla/5.0 (Macintosh...)": ClientOther,
	} {
		if got := ClientOf(ua); got != want {
			t.Errorf("ClientOf(%q) = %q, want %q", ua, got, want)
		}
	}
}

func TestResultAndKind(t *testing.T) {
	cases := []struct {
		method string
		code   int
		want   string
	}{
		{"GET", 200, ResultHit}, {"HEAD", 200, ResultHit}, {"GET", 404, ResultMiss},
		{"PUT", 200, ResultStored}, {"PUT", 400, ResultRejected}, {"GET", 401, ResultRejected},
		{"PUT", 500, ResultError}, {"GET", 503, ResultError}, {"GET", 499, ResultCancelled},
	}
	for _, c := range cases {
		if got := resultOf(c.method, c.code); got != c.want {
			t.Errorf("resultOf(%s, %d) = %s, want %s", c.method, c.code, got, c.want)
		}
	}
	for path, want := range map[string]string{
		"/ac/abc": "ac", "/cas/abc": "cas", "/instance/ac/abc": "ac", "/status": "", "/stats/data": "",
	} {
		if got := kindOf(path); got != want {
			t.Errorf("kindOf(%q) = %q, want %q", path, got, want)
		}
	}
}

// newTestStats returns a Recorder and History using a private registry.
func newTestStats(t *testing.T, file string) (*Recorder, *History) {
	t.Helper()
	reg := prometheus.NewRegistry()
	r := &Recorder{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bazel_remote_http_cache_requests_total"},
			[]string{"client", "kind", "method", "result"}),
		bytes: prometheus.NewCounterVec(prometheus.CounterOpts{Name: "bazel_remote_http_cache_bytes_total"},
			[]string{"client", "direction"}),
		latency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "bazel_remote_http_cache_request_duration_seconds", Buckets: latencyBuckets,
		}, []string{"method"}),
	}
	reg.MustRegister(r.requests, r.bytes, r.latency)
	h := NewHistory(HistoryOptions{
		Dir:        t.TempDir(),
		MaxSize:    1 << 30,
		CacheStats: func() (int64, int) { return 123, 4 },
		File:       file,
		Gatherer:   reg,
		Interval:   time.Minute,
	})
	return r, h
}

func TestRecorderAndHistory(t *testing.T) {
	r, h := newTestStats(t, "")

	handler := r.Wrap(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case req.Method == http.MethodPut:
			_, _ = io.Copy(io.Discard, req.Body)
		case strings.HasSuffix(req.URL.Path, "/missing"):
			http.Error(w, "Not found", http.StatusNotFound)
		default:
			_, _ = w.Write([]byte("0123456789"))
		}
	})
	do := func(method, path, ua, body string) {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("User-Agent", ua)
		handler(httptest.NewRecorder(), req)
	}

	h.record()
	do("GET", "/ac/found", "ccache/4.10", "")
	do("GET", "/ac/found", "ccache/4.10", "")
	do("GET", "/ac/missing", "ccache/4.10", "")
	do("PUT", "/ac/x", "ccache/4.10", "abcdef")
	do("GET", "/ac/missing", "xcode-cas-proxy/1", "")
	do("GET", "/status", "ccache/4.10", "") // Not counted.
	h.record()

	samples := h.Samples(time.Hour, 0)
	if len(samples) != 2 {
		t.Fatalf("expected 2 samples, got %d", len(samples))
	}
	v := samples[1].Values
	for k, want := range map[string]float64{
		"req|ccache|ac|GET|hit":    2,
		"req|ccache|ac|GET|miss":   1,
		"req|ccache|ac|PUT|stored": 1,
		"req|xcode|ac|GET|miss":    1,
		"bytes|ccache|out":         20,
		"bytes|ccache|in":          6,
		keyCacheSize:               123,
		keyItems:                   4,
		keyCacheMax:                1 << 30,
	} {
		if v[k] != want {
			t.Errorf("%s = %v, want %v", k, v[k], want)
		}
	}
	if v["lat|GET|p99"] <= 0 || v[keyFsTotal] <= 0 {
		t.Errorf("expected latency and disk space, got %v", v)
	}

	// Latency is per interval: no requests since the last sample.
	h.record()
	if _, ok := h.Samples(time.Hour, 0)[2].Values["lat|GET|p99"]; ok {
		t.Error("expected no latency without requests")
	}
}

func TestSamplesDownsampling(t *testing.T) {
	_, h := newTestStats(t, "")
	now := time.Now().Unix()
	for i := 0; i < 100; i++ {
		h.samples = append(h.samples, Sample{Time: now - int64(99-i)*60, Values: map[string]float64{
			"req|ccache|ac|GET|hit": float64(i),
			"lat|GET|p99":           float64(i % 10),
		}})
	}

	if got := h.Samples(10*time.Minute, 0); len(got) != 11 {
		t.Errorf("expected the last 11 samples, got %d", len(got))
	}

	got := h.Samples(2*time.Hour, 10)
	if len(got) != 10 {
		t.Fatalf("expected 10 points, got %d", len(got))
	}
	for _, s := range got {
		// Counters keep the last value, latency the highest.
		if s.Values["lat|GET|p99"] != 9 {
			t.Errorf("expected the peak latency to be kept, got %v", s.Values)
		}
	}
	if last := got[len(got)-1]; last.Values["req|ccache|ac|GET|hit"] != 99 || last.Time != now {
		t.Errorf("expected the last point to be the last sample, got %v", last)
	}
}

func TestSaveAndLoad(t *testing.T) {
	file := filepath.Join(t.TempDir(), "stats", "history.json")
	_, h := newTestStats(t, file)
	h.record()
	h.record()
	h.Save()

	_, h2 := newTestStats(t, file)
	h2.load()
	if len(h2.samples) != 2 {
		t.Fatalf("expected 2 loaded samples, got %d", len(h2.samples))
	}
}

func TestHandlers(t *testing.T) {
	_, h := newTestStats(t, "")
	h.record()

	rec := httptest.NewRecorder()
	h.DashboardHandler(rec, httptest.NewRequest("GET", "/stats", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "<html") {
		t.Errorf("unexpected dashboard response %d", rec.Code)
	}

	rec = httptest.NewRecorder()
	h.DataHandler("v1")(rec, httptest.NewRequest("GET", "/stats/data?range=3600", nil))
	var resp dataResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Version != "v1" || len(resp.Samples) != 1 {
		t.Errorf("unexpected data response: %v %+v", err, resp)
	}
}
