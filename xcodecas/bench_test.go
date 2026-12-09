package xcodecas

import (
	"context"
	"io"
	"log"
	"os"
	"testing"

	casv1 "github.com/buchgr/bazel-remote/v2/genproto/compilation_cache_service/cas/v1"
	kvv1 "github.com/buchgr/bazel-remote/v2/genproto/compilation_cache_service/keyvalue/v1"
)

// BenchmarkCacheHit measures a cache hit like clang's: a key query, then
// loading a 20KB output.
func BenchmarkCacheHit(b *testing.B) {
	log.SetOutput(io.Discard)
	defer log.SetOutput(os.Stderr)

	c := startProxy(b, newBazelRemote(b).URL, Options{})
	id := save(b, c, randomBytes(20_000))
	key := randomBytes(32)
	putValue(b, c, key, map[string][]byte{"<output>": id})

	b.SetParallelism(4) // 4 * GOMAXPROCS concurrent requests.
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		ctx := context.Background()
		for pb.Next() {
			v, err := c.kv.GetValue(ctx, &kvv1.GetValueRequest{Key: key})
			if err != nil || v.GetOutcome() != kvv1.GetValueResponse_SUCCESS {
				b.Fatal(err, v.GetOutcome())
			}
			l, err := c.cas.Load(ctx, &casv1.CASLoadRequest{CasId: &casv1.CASDataID{Id: id}})
			if err != nil || l.GetOutcome() != casv1.CASLoadResponse_SUCCESS {
				b.Fatal(err, l.GetOutcome())
			}
		}
	})
}
