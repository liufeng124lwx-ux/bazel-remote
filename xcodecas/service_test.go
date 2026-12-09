package xcodecas

import (
	"bytes"
	"context"
	"crypto/rand"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/buchgr/bazel-remote/v2/cache/disk"
	casv1 "github.com/buchgr/bazel-remote/v2/genproto/compilation_cache_service/cas/v1"
	kvv1 "github.com/buchgr/bazel-remote/v2/genproto/compilation_cache_service/keyvalue/v1"
	"github.com/buchgr/bazel-remote/v2/server"
	testutils "github.com/buchgr/bazel-remote/v2/utils"
)

// newBazelRemote starts a bazel-remote HTTP server, configured like it
// must be for this service.
func newBazelRemote(t testing.TB) *httptest.Server {
	t.Helper()
	dir := t.TempDir()

	c, err := disk.New(dir, 1<<30, disk.WithAccessLogger(testutils.NewSilentLogger()))
	if err != nil {
		t.Fatal(err)
	}
	h := server.NewHTTPCache(c, testutils.NewSilentLogger(), testutils.NewSilentLogger(),
		false /* validateAC */, false, false, false, "", "", 1<<40)

	srv := httptest.NewServer(http.HandlerFunc(h.CacheHandler))
	t.Cleanup(srv.Close)
	return srv
}

type clients struct {
	cas     casv1.CASDBServiceClient
	kv      kvv1.KeyValueDBClient
	service *Service
}

// startProxy serves a Service for the backend at url on a unix socket, and
// returns clients connected to it like clang's.
func startProxy(t testing.TB, url string, opts Options) clients {
	t.Helper()

	// Unix socket paths are limited to ~100 bytes, so avoid the long
	// default temp dir on macOS.
	dir, err := os.MkdirTemp("/tmp", "xcas")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	socket := filepath.Join(dir, "cas.sock")

	backend, err := NewHTTPBackend(url, 16)
	if err != nil {
		t.Fatal(err)
	}
	service := NewService(backend, opts)

	lis, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.MaxRecvMsgSize(1<<30), grpc.MaxSendMsgSize(1<<30))
	casv1.RegisterCASDBServiceServer(srv, service)
	kvv1.RegisterKeyValueDBServer(srv, service)
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)

	conn, err := grpc.NewClient("unix:"+socket,
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(1<<30), grpc.MaxCallSendMsgSize(1<<30)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })

	return clients{casv1.NewCASDBServiceClient(conn), kvv1.NewKeyValueDBClient(conn), service}
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func save(t testing.TB, c clients, data []byte) []byte {
	t.Helper()
	resp, err := c.cas.Save(context.Background(), &casv1.CASSaveRequest{Data: &casv1.CASBlob{
		Blob: &casv1.CASBytes{Contents: &casv1.CASBytes_Data{Data: data}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.GetError() != nil {
		t.Fatal(resp.GetError().GetDescription())
	}
	return resp.GetCasId().GetId()
}

func load(t testing.TB, c clients, id []byte) ([]byte, bool) {
	t.Helper()
	resp, err := c.cas.Load(context.Background(), &casv1.CASLoadRequest{
		CasId: &casv1.CASDataID{Id: id}, WriteToDisk: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	switch resp.GetOutcome() {
	case casv1.CASLoadResponse_OBJECT_NOT_FOUND:
		return nil, false
	case casv1.CASLoadResponse_SUCCESS:
		blob := resp.GetData().GetBlob()
		if _, ok := blob.GetContents().(*casv1.CASBytes_Data); !ok {
			t.Fatal("expected the data inline, not as a file path")
		}
		return blob.GetData(), true
	default:
		t.Fatalf("unexpected outcome %v: %v", resp.GetOutcome(), resp.GetError())
		return nil, false
	}
}

func TestSaveLoad(t *testing.T) {
	c := startProxy(t, newBazelRemote(t).URL, Options{})

	// Clients save an empty blob first, to learn the ID size.
	if id := save(t, c, nil); len(id) != IDSize {
		t.Fatalf("expected a %d byte ID, got %d", IDSize, len(id))
	}

	data := randomBytes(1000)
	id := save(t, c, data)
	if !bytes.Equal(save(t, c, data), id) {
		t.Fatal("expected the same ID for the same data")
	}
	got, found := load(t, c, id)
	if !found || !bytes.Equal(got, data) {
		t.Fatal("expected to load the saved data")
	}

	// Unknown and foreign IDs are misses, not errors.
	if _, found := load(t, c, randomBytes(IDSize)); found {
		t.Error("expected unknown ID to be a miss")
	}
	if _, found := load(t, c, []byte("short")); found {
		t.Error("expected malformed ID to be a miss")
	}
}

// clang saves outputs by passing the path of the file to the service.
func TestSaveFilePath(t *testing.T) {
	c := startProxy(t, newBazelRemote(t).URL, Options{})

	data := randomBytes(100_000)
	path := filepath.Join(t.TempDir(), "foo.o")
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}

	resp, err := c.cas.Save(context.Background(), &casv1.CASSaveRequest{Data: &casv1.CASBlob{
		Blob: &casv1.CASBytes{Contents: &casv1.CASBytes_FilePath{FilePath: path}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	id := resp.GetCasId().GetId()
	if !bytes.Equal(id, save(t, c, data)) {
		t.Fatal("expected the same ID for a file and its data")
	}
	if got, found := load(t, c, id); !found || !bytes.Equal(got, data) {
		t.Fatal("expected to load the saved file")
	}

	// A missing file is a local problem, reported as an error response.
	resp, err = c.cas.Save(context.Background(), &casv1.CASSaveRequest{Data: &casv1.CASBlob{
		Blob: &casv1.CASBytes{Contents: &casv1.CASBytes_FilePath{FilePath: path + ".missing"}},
	}})
	if err != nil || resp.GetError() == nil {
		t.Fatalf("expected an error response, got %v, %v", resp, err)
	}
}

func TestPutGetWithReferences(t *testing.T) {
	c := startProxy(t, newBazelRemote(t).URL, Options{})

	leaf1, leaf2 := save(t, c, []byte("leaf 1")), save(t, c, []byte("leaf 2"))
	data := []byte("node")
	put := func(refs ...[]byte) []byte {
		obj := &casv1.CASObject{Blob: &casv1.CASBytes{Contents: &casv1.CASBytes_Data{Data: data}}}
		for _, r := range refs {
			obj.References = append(obj.References, &casv1.CASDataID{Id: r})
		}
		resp, err := c.cas.Put(context.Background(), &casv1.CASPutRequest{Data: obj})
		if err != nil || resp.GetError() != nil {
			t.Fatal(err, resp.GetError())
		}
		return resp.GetCasId().GetId()
	}

	id := put(leaf1, leaf2)
	if bytes.Equal(id, put(leaf2, leaf1)) || bytes.Equal(id, put()) {
		t.Fatal("expected the references to be part of the ID")
	}
	if !bytes.Equal(put(), save(t, c, data)) {
		t.Fatal("expected an object without references to have the same ID as a blob")
	}

	resp, err := c.cas.Get(context.Background(), &casv1.CASGetRequest{CasId: &casv1.CASDataID{Id: id}})
	if err != nil || resp.GetOutcome() != casv1.CASGetResponse_SUCCESS {
		t.Fatal(err, resp.GetOutcome())
	}
	obj := resp.GetData()
	if !bytes.Equal(obj.GetBlob().GetData(), data) || len(obj.GetReferences()) != 2 ||
		!bytes.Equal(obj.GetReferences()[0].GetId(), leaf1) || !bytes.Equal(obj.GetReferences()[1].GetId(), leaf2) {
		t.Fatalf("unexpected object: %v", obj)
	}

	// Load returns the data of objects with references too.
	if got, found := load(t, c, id); !found || !bytes.Equal(got, data) {
		t.Fatal("expected Load to return the data of the object")
	}
}

func getValue(t testing.TB, c clients, key []byte) map[string][]byte {
	t.Helper()
	resp, err := c.kv.GetValue(context.Background(), &kvv1.GetValueRequest{Key: key})
	if err != nil {
		t.Fatal(err)
	}
	switch resp.GetOutcome() {
	case kvv1.GetValueResponse_KEY_NOT_FOUND:
		return nil
	case kvv1.GetValueResponse_SUCCESS:
		return resp.GetValue().GetEntries()
	default:
		t.Fatalf("unexpected outcome %v: %v", resp.GetOutcome(), resp.GetError())
		return nil
	}
}

func putValue(t testing.TB, c clients, key []byte, entries map[string][]byte) {
	t.Helper()
	resp, err := c.kv.PutValue(context.Background(), &kvv1.PutValueRequest{
		Key: key, Value: &kvv1.Value{Entries: entries},
	})
	if err != nil || resp.GetError() != nil {
		t.Fatal(err, resp.GetError())
	}
}

func TestKeyValue(t *testing.T) {
	url := newBazelRemote(t).URL
	c := startProxy(t, url, Options{})

	key := randomBytes(32)
	if getValue(t, c, key) != nil {
		t.Fatal("expected unknown key to be a miss")
	}

	entries := map[string][]byte{"<output>": randomBytes(IDSize), "<serial-diags>": randomBytes(IDSize)}
	putValue(t, c, key, entries)
	got := getValue(t, c, key)
	if len(got) != 2 || !bytes.Equal(got["<output>"], entries["<output>"]) ||
		!bytes.Equal(got["<serial-diags>"], entries["<serial-diags>"]) {
		t.Fatalf("unexpected value: %v", got)
	}

	// Another namespace does not see it, the same one does.
	if getValue(t, startProxy(t, url, Options{Namespace: "other"}), key) != nil {
		t.Error("expected namespaces to be separate")
	}
	if getValue(t, startProxy(t, url, Options{}), key) == nil {
		t.Error("expected another proxy with the same namespace to share results")
	}
}

func TestLargeObject(t *testing.T) {
	c := startProxy(t, newBazelRemote(t).URL, Options{})

	data := randomBytes(20 << 20)
	id := save(t, c, data)
	if got, found := load(t, c, id); !found || !bytes.Equal(got, data) {
		t.Fatal("expected to load the large object")
	}
}

// Backend problems must never become errors, since clang fails the build
// on errors from the service.
func TestBackendDown(t *testing.T) {
	srv := newBazelRemote(t)
	url := srv.URL
	srv.Close()

	c := startProxy(t, url, Options{})

	if id := save(t, c, []byte("data")); len(id) != IDSize {
		t.Fatal("expected Save to return an ID even if the upload failed")
	}
	if _, found := load(t, c, randomBytes(IDSize)); found {
		t.Fatal("expected a miss")
	}
	putValue(t, c, []byte("key"), map[string][]byte{"<output>": randomBytes(IDSize)})
	if getValue(t, c, []byte("key")) != nil {
		t.Fatal("expected a miss")
	}
	if c.service.Stats.BackendErrors.Load() == 0 {
		t.Fatal("expected backend errors to be counted")
	}
}

// When the backend hangs, requests time out, and after a few failures the
// backend is skipped, so builds are not slowed down by every request.
func TestBackendHangs(t *testing.T) {
	hang := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-hang
	}))
	defer srv.Close()
	defer close(hang)

	c := startProxy(t, srv.URL, Options{
		ReadTimeout:      100 * time.Millisecond,
		BreakerThreshold: 3,
		BreakerCooldown:  time.Minute,
	})

	for i := 0; i < 3; i++ {
		if getValue(t, c, []byte("key")) != nil {
			t.Fatal("expected a miss")
		}
	}

	start := time.Now()
	for i := 0; i < 100; i++ {
		if getValue(t, c, []byte("key")) != nil {
			t.Fatal("expected a miss")
		}
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("expected the backend to be skipped, 100 requests took %s", elapsed)
	}
}

func TestBreakerRecovers(t *testing.T) {
	now := time.Now()
	b := newBreaker(nil, 2, time.Minute)
	b.now = func() time.Time { return now }

	ctx := context.Background()
	failure := &errStatus{code: 503}
	b.record(ctx, failure)
	if b.allow() != nil {
		t.Fatal("expected the breaker to stay closed after one failure")
	}
	b.record(ctx, failure)
	if b.allow() == nil {
		t.Fatal("expected the breaker to open")
	}

	// Rejected requests (4xx) mean the backend is up.
	now = now.Add(2 * time.Minute)
	if b.allow() != nil {
		t.Fatal("expected the breaker to allow a request after the cooldown")
	}
	b.record(ctx, nil)
	b.record(ctx, &errStatus{code: 400})
	b.record(ctx, &errStatus{code: 400})
	if b.allow() != nil {
		t.Fatal("expected the breaker to stay closed")
	}
}

func TestParseRecord(t *testing.T) {
	refs := [][]byte{randomBytes(32), randomBytes(80)}
	header, err := recordHeader(refs)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("data")
	gotRefs, gotData, err := parseRecord(append(append([]byte{}, header...), data...))
	if err != nil || len(gotRefs) != 2 || !bytes.Equal(gotRefs[1], refs[1]) || !bytes.Equal(gotData, data) {
		t.Fatalf("unexpected result: %v %q %v", gotRefs, gotData, err)
	}

	for _, bad := range [][]byte{nil, []byte("xcas"), []byte("xxxx\x01"), append(recordMagic[:5:5], 5, 1)} {
		if _, _, err := parseRecord(bad); err == nil {
			t.Errorf("expected an error for %q", bad)
		}
	}
	if _, err := recordHeader([][]byte{randomBytes(81)}); err == nil {
		t.Error("expected an error for a too long reference")
	}
}
