package xcodecas

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/klauspost/compress/zstd"
)

// Backend stores CAS records and key-value entries. Get methods return
// (nil, nil) if the item does not exist.
type Backend interface {
	GetCAS(ctx context.Context, id []byte) ([]byte, error)
	PutCAS(ctx context.Context, id []byte, size int64, record io.Reader) error
	GetKV(ctx context.Context, key []byte) ([]byte, error)
	PutKV(ctx context.Context, key []byte, value []byte) error
}

// UserAgent identifies requests from the proxy, so that the bazel-remote
// statistics can tell Xcode apart from ccache.
const UserAgent = "xcode-cas-proxy/1"

// HTTPBackend talks to a bazel-remote server over its HTTP API. CAS records
// are stored as CAS blobs (verified and compressed by bazel-remote) and
// key-value entries as AC entries, which requires bazel-remote to run with
// --disable_http_ac_validation.
type HTTPBackend struct {
	baseURL string
	client  *http.Client

	encoders sync.Pool
	decoders sync.Pool
}

// NewHTTPBackend returns a backend for the bazel-remote server at baseURL,
// eg "http://user:pass@cache.example.com:8080". Credentials in the URL are
// sent with basic authentication.
func NewHTTPBackend(baseURL string, maxConnsPerHost int) (*HTTPBackend, error) {
	u, err := url.Parse(baseURL)
	if err != nil {
		return nil, fmt.Errorf("invalid backend URL %q: %w", baseURL, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return nil, fmt.Errorf("invalid backend URL %q: scheme must be http or https", baseURL)
	}

	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:        maxConnsPerHost,
		MaxIdleConnsPerHost: maxConnsPerHost,
		IdleConnTimeout:     90 * time.Second,
		// We compress CAS blobs ourselves, and ask for compressed blobs
		// explicitly.
		DisableCompression: true,
	}

	return &HTTPBackend{
		baseURL: strings.TrimSuffix(baseURL, "/"),
		client:  &http.Client{Transport: transport},
	}, nil
}

// errStatus is returned for unexpected HTTP status codes.
type errStatus struct {
	method string
	path   string
	code   int
	body   string
}

func (e *errStatus) Error() string {
	return fmt.Sprintf("%s %s: unexpected status %d: %s", e.method, e.path, e.code, e.body)
}

func statusErr(resp *http.Response, path string) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	return &errStatus{resp.Request.Method, path, resp.StatusCode, strings.TrimSpace(string(body))}
}

func casPath(id []byte) string { return "/cas/" + hex.EncodeToString(id) }

func acPath(hash []byte) string { return "/ac/" + hex.EncodeToString(hash) }

func (b *HTTPBackend) get(ctx context.Context, path string, zstdEncoded bool) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, b.baseURL+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", UserAgent)
	if zstdEncoded {
		req.Header.Set("Accept-Encoding", "zstd")
	}

	resp, err := b.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, nil
	}
	if resp.StatusCode != http.StatusOK {
		return nil, statusErr(resp, path)
	}

	if resp.Header.Get("Content-Encoding") != "zstd" {
		return io.ReadAll(resp.Body)
	}

	dec, _ := b.decoders.Get().(*zstd.Decoder)
	if dec == nil {
		dec, err = zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
		if err != nil {
			return nil, err
		}
	}
	defer b.decoders.Put(dec)
	if err := dec.Reset(resp.Body); err != nil {
		return nil, err
	}
	return io.ReadAll(dec)
}

func (b *HTTPBackend) put(ctx context.Context, path string, size int64, body io.Reader, zstdEncoded bool) error {
	if zstdEncoded {
		enc, _ := b.encoders.Get().(*zstd.Encoder)
		if enc == nil {
			var err error
			enc, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest),
				zstd.WithEncoderConcurrency(1))
			if err != nil {
				return err
			}
		}

		pr, pw := io.Pipe()
		enc.Reset(pw)
		src := body
		go func() {
			_, err := io.Copy(enc, src)
			if err == nil {
				err = enc.Close()
			}
			b.encoders.Put(enc)
			_ = pw.CloseWithError(err)
		}()
		defer func() { _ = pr.Close() }()
		body = pr
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPut, b.baseURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", UserAgent)
	if zstdEncoded {
		// The compressed size is unknown, bazel-remote reads the size of
		// the uncompressed blob from this header.
		req.Header.Set("Content-Encoding", "zstd")
		req.Header.Set("X-Digest-SizeBytes", strconv.FormatInt(size, 10))
		req.ContentLength = -1
	} else {
		req.ContentLength = size
	}

	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)

	if resp.StatusCode != http.StatusOK {
		return statusErr(resp, path)
	}
	return nil
}

func (b *HTTPBackend) GetCAS(ctx context.Context, id []byte) ([]byte, error) {
	return b.get(ctx, casPath(id), true)
}

func (b *HTTPBackend) PutCAS(ctx context.Context, id []byte, size int64, record io.Reader) error {
	return b.put(ctx, casPath(id), size, record, true)
}

func (b *HTTPBackend) GetKV(ctx context.Context, key []byte) ([]byte, error) {
	return b.get(ctx, acPath(key), false)
}

func (b *HTTPBackend) PutKV(ctx context.Context, key []byte, value []byte) error {
	return b.put(ctx, acPath(key), int64(len(value)), bytes.NewReader(value), false)
}

// errBackendUnavailable is returned while the circuit breaker is open.
var errBackendUnavailable = errors.New("backend unavailable, skipping it for a while")

// breaker wraps a Backend and stops sending requests to it for a while
// after several consecutive failures, so that builds do not wait for
// timeouts on every request when the backend is down or unreachable (eg a
// laptop that is offline).
type breaker struct {
	Backend

	threshold int
	cooldown  time.Duration
	now       func() time.Time

	mu        sync.Mutex
	failures  int
	openUntil time.Time
}

func newBreaker(b Backend, threshold int, cooldown time.Duration) *breaker {
	return &breaker{Backend: b, threshold: threshold, cooldown: cooldown, now: time.Now}
}

func (b *breaker) allow() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.now().Before(b.openUntil) {
		return errBackendUnavailable
	}
	return nil
}

func (b *breaker) record(ctx context.Context, err error) {
	if err != nil && ctx.Err() != nil && !errors.Is(err, context.DeadlineExceeded) {
		// The client went away, this says nothing about the backend.
		return
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if err == nil {
		b.failures = 0
		return
	}
	var se *errStatus
	if errors.As(err, &se) && se.code < 500 {
		// The backend is up, but rejected this request.
		return
	}

	b.failures++
	if b.failures >= b.threshold && !b.now().Before(b.openUntil) {
		b.openUntil = b.now().Add(b.cooldown)
		logf("backend failed %d times in a row, skipping it for %s: %v", b.failures, b.cooldown, err)
	}
}

func (b *breaker) GetCAS(ctx context.Context, id []byte) ([]byte, error) {
	if err := b.allow(); err != nil {
		return nil, err
	}
	data, err := b.Backend.GetCAS(ctx, id)
	b.record(ctx, err)
	return data, err
}

func (b *breaker) PutCAS(ctx context.Context, id []byte, size int64, record io.Reader) error {
	if err := b.allow(); err != nil {
		return err
	}
	err := b.Backend.PutCAS(ctx, id, size, record)
	b.record(ctx, err)
	return err
}

func (b *breaker) GetKV(ctx context.Context, key []byte) ([]byte, error) {
	if err := b.allow(); err != nil {
		return nil, err
	}
	data, err := b.Backend.GetKV(ctx, key)
	b.record(ctx, err)
	return data, err
}

func (b *breaker) PutKV(ctx context.Context, key []byte, value []byte) error {
	if err := b.allow(); err != nil {
		return err
	}
	err := b.Backend.PutKV(ctx, key, value)
	b.record(ctx, err)
	return err
}
