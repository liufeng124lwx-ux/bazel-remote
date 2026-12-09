package xcodecas

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log"
	"os"
	"sync/atomic"
	"time"

	"google.golang.org/protobuf/proto"

	casv1 "github.com/buchgr/bazel-remote/v2/genproto/compilation_cache_service/cas/v1"
	kvv1 "github.com/buchgr/bazel-remote/v2/genproto/compilation_cache_service/keyvalue/v1"
)

var logf = log.Printf

// Options configure a Service.
type Options struct {
	// Mixed into every key-value key. Changing it starts an empty cache,
	// eg to separate teams or to invalidate the cache.
	Namespace string

	// Timeouts for requests to the backend. On a timeout, reads are
	// cache misses and writes are dropped.
	ReadTimeout  time.Duration
	WriteTimeout time.Duration

	// The circuit breaker opens after this many consecutive backend
	// failures, for this long.
	BreakerThreshold int
	BreakerCooldown  time.Duration
}

func (o *Options) setDefaults() {
	if o.ReadTimeout <= 0 {
		o.ReadTimeout = 10 * time.Second
	}
	if o.WriteTimeout <= 0 {
		o.WriteTimeout = 60 * time.Second
	}
	if o.BreakerThreshold <= 0 {
		o.BreakerThreshold = 5
	}
	if o.BreakerCooldown <= 0 {
		o.BreakerCooldown = 30 * time.Second
	}
}

// Service implements the LLVM compilation caching service (the CASDBService
// and KeyValueDB gRPC services) on top of a Backend.
//
// clang fails the compilation when the service returns an error, so backend
// problems never become errors: reads become cache misses, and writes are
// dropped (the object ID is still returned, the object will be a miss).
type Service struct {
	casv1.UnimplementedCASDBServiceServer
	kvv1.UnimplementedKeyValueDBServer

	backend Backend
	opts    Options

	Stats Stats
}

// Stats counts requests, for logging.
type Stats struct {
	KVHits, KVMisses, KVPuts     atomic.Int64
	CASHits, CASMisses, CASPuts  atomic.Int64
	CASBytesDown, CASBytesUp     atomic.Int64
	BackendErrors, DroppedWrites atomic.Int64
	DroppedWritesBytes           atomic.Int64

	// Errors that are returned to the client, eg unreadable files.
	LocalErrors atomic.Int64
}

func (s *Stats) String() string {
	return fmt.Sprintf("kv: %d hits, %d misses, %d puts; cas: %d hits, %d misses, %d puts, "+
		"%d MB down, %d MB up; %d backend errors, %d dropped writes, %d local errors",
		s.KVHits.Load(), s.KVMisses.Load(), s.KVPuts.Load(),
		s.CASHits.Load(), s.CASMisses.Load(), s.CASPuts.Load(),
		s.CASBytesDown.Load()>>20, s.CASBytesUp.Load()>>20,
		s.BackendErrors.Load(), s.DroppedWrites.Load(), s.LocalErrors.Load())
}

// NewService returns a Service storing data in backend.
func NewService(backend Backend, opts Options) *Service {
	opts.setDefaults()
	return &Service{
		backend: newBreaker(backend, opts.BreakerThreshold, opts.BreakerCooldown),
		opts:    opts,
	}
}

func (s *Service) backendError(op string, err error) {
	s.Stats.BackendErrors.Add(1)
	if err != errBackendUnavailable {
		logf("%s: %v", op, err)
	}
}

// kvKey maps a client key to the backend key, which must be a SHA256 hash.
func (s *Service) kvKey(key []byte) []byte {
	h := sha256.New()
	h.Write([]byte("xcode-cas-kv/v1\x00"))
	h.Write([]byte(s.opts.Namespace))
	h.Write([]byte{0})
	h.Write(key)
	return h.Sum(nil)
}

// MARK: KeyValueDB

func (s *Service) GetValue(ctx context.Context, req *kvv1.GetValueRequest) (*kvv1.GetValueResponse, error) {
	miss := &kvv1.GetValueResponse{Outcome: kvv1.GetValueResponse_KEY_NOT_FOUND}

	ctx, cancel := context.WithTimeout(ctx, s.opts.ReadTimeout)
	defer cancel()

	data, err := s.backend.GetKV(ctx, s.kvKey(req.GetKey()))
	if err != nil {
		s.backendError("GetValue", err)
		s.Stats.KVMisses.Add(1)
		return miss, nil
	}
	if data == nil {
		s.Stats.KVMisses.Add(1)
		return miss, nil
	}

	value := &kvv1.Value{}
	if err := proto.Unmarshal(data, value); err != nil {
		logf("GetValue: ignoring malformed value: %v", err)
		s.Stats.KVMisses.Add(1)
		return miss, nil
	}

	s.Stats.KVHits.Add(1)
	return &kvv1.GetValueResponse{
		Outcome:  kvv1.GetValueResponse_SUCCESS,
		Contents: &kvv1.GetValueResponse_Value{Value: value},
	}, nil
}

func (s *Service) PutValue(ctx context.Context, req *kvv1.PutValueRequest) (*kvv1.PutValueResponse, error) {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(req.GetValue())
	if err != nil {
		// Not a backend problem, but failing the build for a cache
		// write is never worth it.
		s.Stats.LocalErrors.Add(1)
		logf("PutValue: failed to marshal value: %v", err)
		return &kvv1.PutValueResponse{}, nil
	}

	ctx, cancel := context.WithTimeout(ctx, s.opts.WriteTimeout)
	defer cancel()

	s.Stats.KVPuts.Add(1)
	if err := s.backend.PutKV(ctx, s.kvKey(req.GetKey()), data); err != nil {
		s.backendError("PutValue", err)
		s.Stats.DroppedWrites.Add(1)
	}
	return &kvv1.PutValueResponse{}, nil
}

// MARK: CASDBService

// load returns the references and data of the object with the given ID, or
// nil refs and data if it is not available.
func (s *Service) load(ctx context.Context, op string, id []byte) (refs [][]byte, data []byte, found bool) {
	if len(id) != IDSize {
		// Not one of ours, eg from another service.
		s.Stats.CASMisses.Add(1)
		return nil, nil, false
	}

	ctx, cancel := context.WithTimeout(ctx, s.opts.ReadTimeout)
	defer cancel()

	record, err := s.backend.GetCAS(ctx, id)
	if err != nil {
		s.backendError(op, err)
		s.Stats.CASMisses.Add(1)
		return nil, nil, false
	}
	if record == nil {
		s.Stats.CASMisses.Add(1)
		return nil, nil, false
	}

	refs, data, err = parseRecord(record)
	if err != nil {
		logf("%s: ignoring malformed record %x: %v", op, id, err)
		s.Stats.CASMisses.Add(1)
		return nil, nil, false
	}

	s.Stats.CASHits.Add(1)
	s.Stats.CASBytesDown.Add(int64(len(record)))
	return refs, data, true
}

// We always return data inline, never as a file path: the client renames
// returned files into place, which fails across volumes.

func (s *Service) Load(ctx context.Context, req *casv1.CASLoadRequest) (*casv1.CASLoadResponse, error) {
	_, data, found := s.load(ctx, "Load", req.GetCasId().GetId())
	if !found {
		return &casv1.CASLoadResponse{Outcome: casv1.CASLoadResponse_OBJECT_NOT_FOUND}, nil
	}
	return &casv1.CASLoadResponse{
		Outcome: casv1.CASLoadResponse_SUCCESS,
		Contents: &casv1.CASLoadResponse_Data{Data: &casv1.CASBlob{
			Blob: &casv1.CASBytes{Contents: &casv1.CASBytes_Data{Data: data}},
		}},
	}, nil
}

func (s *Service) Get(ctx context.Context, req *casv1.CASGetRequest) (*casv1.CASGetResponse, error) {
	refs, data, found := s.load(ctx, "Get", req.GetCasId().GetId())
	if !found {
		return &casv1.CASGetResponse{Outcome: casv1.CASGetResponse_OBJECT_NOT_FOUND}, nil
	}
	obj := &casv1.CASObject{
		Blob: &casv1.CASBytes{Contents: &casv1.CASBytes_Data{Data: data}},
	}
	for _, ref := range refs {
		obj.References = append(obj.References, &casv1.CASDataID{Id: ref})
	}
	return &casv1.CASGetResponse{
		Outcome:  casv1.CASGetResponse_SUCCESS,
		Contents: &casv1.CASGetResponse_Data{Data: obj},
	}, nil
}

// store computes the ID of an object and uploads it. Only local problems
// (eg an unreadable file) are returned as errors.
func (s *Service) store(ctx context.Context, op string, blob *casv1.CASBytes, refs []*casv1.CASDataID) ([]byte, error) {
	refBytes := make([][]byte, 0, len(refs))
	for _, ref := range refs {
		refBytes = append(refBytes, ref.GetId())
	}
	header, err := recordHeader(refBytes)
	if err != nil {
		return nil, err
	}

	var id []byte
	var size int64
	var open func() (io.ReadCloser, error)

	if path, ok := blob.GetContents().(*casv1.CASBytes_FilePath); ok {
		// Hash the file, then stream it again for the upload, to not
		// keep large outputs in memory.
		f, err := os.Open(path.FilePath)
		if err != nil {
			return nil, err
		}
		h := newRecordHasher(header)
		n, err := io.Copy(h, f)
		_ = f.Close()
		if err != nil {
			return nil, fmt.Errorf("failed to read %q: %w", path.FilePath, err)
		}
		id = h.Sum(nil)
		size = int64(len(header)) + n
		open = func() (io.ReadCloser, error) {
			f, err := os.Open(path.FilePath)
			if err != nil {
				return nil, err
			}
			return readCloser{io.MultiReader(bytes.NewReader(header), io.LimitReader(f, n)), f}, nil
		}
	} else {
		data := blob.GetData()
		id = objectID(header, data)
		size = int64(len(header) + len(data))
		open = func() (io.ReadCloser, error) {
			return io.NopCloser(io.MultiReader(bytes.NewReader(header), bytes.NewReader(data))), nil
		}
	}

	ctx, cancel := context.WithTimeout(ctx, s.opts.WriteTimeout)
	defer cancel()

	s.Stats.CASPuts.Add(1)
	rc, err := open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = rc.Close() }()

	if err := s.backend.PutCAS(ctx, id, size, rc); err != nil {
		// The client gets the ID anyway, loading it will be a miss.
		s.backendError(op, err)
		s.Stats.DroppedWrites.Add(1)
		s.Stats.DroppedWritesBytes.Add(size)
		return id, nil
	}
	s.Stats.CASBytesUp.Add(size)
	return id, nil
}

type readCloser struct {
	io.Reader
	io.Closer
}

func (s *Service) Save(ctx context.Context, req *casv1.CASSaveRequest) (*casv1.CASSaveResponse, error) {
	id, err := s.store(ctx, "Save", req.GetData().GetBlob(), nil)
	if err != nil {
		s.Stats.LocalErrors.Add(1)
		logf("Save: %v", err)
		return &casv1.CASSaveResponse{Contents: &casv1.CASSaveResponse_Error{
			Error: &casv1.ResponseError{Description: err.Error()},
		}}, nil
	}
	return &casv1.CASSaveResponse{Contents: &casv1.CASSaveResponse_CasId{
		CasId: &casv1.CASDataID{Id: id},
	}}, nil
}

func (s *Service) Put(ctx context.Context, req *casv1.CASPutRequest) (*casv1.CASPutResponse, error) {
	id, err := s.store(ctx, "Put", req.GetData().GetBlob(), req.GetData().GetReferences())
	if err != nil {
		s.Stats.LocalErrors.Add(1)
		logf("Put: %v", err)
		return &casv1.CASPutResponse{Contents: &casv1.CASPutResponse_Error{
			Error: &casv1.ResponseError{Description: err.Error()},
		}}, nil
	}
	return &casv1.CASPutResponse{Contents: &casv1.CASPutResponse_CasId{
		CasId: &casv1.CASDataID{Id: id},
	}}, nil
}
