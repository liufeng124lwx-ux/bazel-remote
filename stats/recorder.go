// Package stats records cache hits, misses, traffic and latency of HTTP
// cache requests per client tool (ccache, Xcode, Bazel), keeps a history
// of them together with the state of the server, and serves a dashboard.
package stats

import (
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Clients, as identified by their User-Agent.
const (
	ClientCcache = "ccache"
	ClientXcode  = "xcode"
	ClientBazel  = "bazel"
	ClientOther  = "other"
)

// ClientOf returns the client tool that sent a request with the given
// User-Agent.
func ClientOf(userAgent string) string {
	ua := strings.ToLower(userAgent)
	switch {
	case strings.Contains(ua, "xcode-cas-proxy"):
		return ClientXcode
	// ccache's HTTP storage uses cpp-httplib, or curl in storage helpers.
	case strings.Contains(ua, "ccache"), strings.Contains(ua, "cpp-httplib"):
		return ClientCcache
	case strings.Contains(ua, "bazel"):
		return ClientBazel
	default:
		return ClientOther
	}
}

// Request results.
const (
	ResultHit       = "hit"       // GET/HEAD found.
	ResultMiss      = "miss"      // GET/HEAD not found.
	ResultStored    = "stored"    // PUT succeeded.
	ResultRejected  = "rejected"  // 4xx, eg too large or bad request.
	ResultError     = "error"     // 5xx, a problem on the server.
	ResultCancelled = "cancelled" // The client went away.
)

const statusClientClosedRequest = 499

func resultOf(method string, code int) string {
	switch {
	case code == statusClientClosedRequest:
		return ResultCancelled
	case code >= 500:
		return ResultError
	case method == http.MethodPut && code < 300:
		return ResultStored
	case code < 300:
		return ResultHit
	case code == http.StatusNotFound:
		return ResultMiss
	default:
		return ResultRejected
	}
}

// kindOf returns the kind of cache entry of a request path, "ac" or "cas",
// or "" for other paths. Paths may start with an instance name.
func kindOf(path string) string {
	switch {
	case strings.Contains(path, "/ac/"), strings.HasPrefix(path, "ac/"):
		return "ac"
	case strings.Contains(path, "/cas/"), strings.HasPrefix(path, "cas/"):
		return "cas"
	default:
		return ""
	}
}

var latencyBuckets = []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60}

// Recorder counts HTTP cache requests.
type Recorder struct {
	requests *prometheus.CounterVec
	bytes    *prometheus.CounterVec
	latency  *prometheus.HistogramVec
}

// NewRecorder returns a Recorder, registered with the default prometheus
// registry.
func NewRecorder() *Recorder {
	r := &Recorder{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bazel_remote_http_cache_requests_total",
			Help: "HTTP cache requests, by client tool, entry kind, method and result (hit, miss, stored, rejected, error, cancelled).",
		}, []string{"client", "kind", "method", "result"}),
		bytes: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bazel_remote_http_cache_bytes_total",
			Help: "Bytes of HTTP cache request and response bodies, by client tool and direction (in: uploaded to the server, out: downloaded).",
		}, []string{"client", "direction"}),
		latency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "bazel_remote_http_cache_request_duration_seconds",
			Help:    "Duration of HTTP cache requests, by method.",
			Buckets: latencyBuckets,
		}, []string{"method"}),
	}
	prometheus.MustRegister(r.requests, r.bytes, r.latency)
	return r
}

// Wrap returns a handler that records the requests handled by next.
func (r *Recorder) Wrap(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		kind := kindOf(req.URL.Path)
		if kind == "" {
			next(w, req)
			return
		}

		start := time.Now()
		rw := &responseWriter{ResponseWriter: w, code: http.StatusOK}
		var body *countingReader
		if req.Body != nil {
			body = &countingReader{ReadCloser: req.Body}
			req.Body = body
		}

		next(rw, req)

		method := req.Method
		client := ClientOf(req.UserAgent())
		result := resultOf(method, rw.code)
		if req.Context().Err() != nil {
			// The handler returns without a response when the client
			// went away.
			result = ResultCancelled
		}
		r.requests.WithLabelValues(client, kind, method, result).Inc()
		r.latency.WithLabelValues(method).Observe(time.Since(start).Seconds())
		// Only count cached data, not error messages.
		if rw.written > 0 && result == ResultHit {
			r.bytes.WithLabelValues(client, "out").Add(float64(rw.written))
		}
		if body != nil && body.n > 0 {
			r.bytes.WithLabelValues(client, "in").Add(float64(body.n))
		}
	}
}

type responseWriter struct {
	http.ResponseWriter
	code        int
	wroteHeader bool
	written     int64
}

func (w *responseWriter) WriteHeader(code int) {
	if !w.wroteHeader {
		w.code = code
		w.wroteHeader = true
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *responseWriter) Write(b []byte) (int, error) {
	w.wroteHeader = true
	n, err := w.ResponseWriter.Write(b)
	w.written += int64(n)
	return n, err
}

// ReadFrom keeps the sendfile optimization of the wrapped ResponseWriter.
func (w *responseWriter) ReadFrom(src io.Reader) (int64, error) {
	w.wroteHeader = true
	var n int64
	var err error
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err = rf.ReadFrom(src)
	} else {
		n, err = io.Copy(w.ResponseWriter, src)
	}
	w.written += n
	return n, err
}

func (w *responseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *responseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

type countingReader struct {
	io.ReadCloser
	n int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.n += int64(n)
	return n, err
}
