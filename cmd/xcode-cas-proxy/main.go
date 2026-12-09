// xcode-cas-proxy serves the LLVM compilation caching service on a unix
// socket for Xcode / clang, and stores the data in a bazel-remote server.
//
// Point Xcode at it with these build settings:
//
//	COMPILATION_CACHE_ENABLE_CACHING = YES
//	COMPILATION_CACHE_REMOTE_SERVICE_PATH = <the -socket path>
//
// The bazel-remote server must run with --disable_http_ac_validation.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"math"
	"net"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"google.golang.org/grpc"

	casv1 "github.com/buchgr/bazel-remote/v2/genproto/compilation_cache_service/cas/v1"
	kvv1 "github.com/buchgr/bazel-remote/v2/genproto/compilation_cache_service/keyvalue/v1"
	"github.com/buchgr/bazel-remote/v2/xcodecas"
)

func defaultSocketPath() string {
	dir, err := os.UserCacheDir()
	if err != nil {
		dir = os.TempDir()
	}
	return filepath.Join(dir, "xcode-cas-proxy", "cas.sock")
}

func main() {
	socket := flag.String("socket", defaultSocketPath(), "The unix socket to listen on, for COMPILATION_CACHE_REMOTE_SERVICE_PATH.")
	remote := flag.String("remote", "", "The base URL of the bazel-remote server, eg http://cache.example.com:8080 (required). "+
		"Credentials for basic authentication can be included: http://user:pass@host:port")
	namespace := flag.String("namespace", "", "Mixed into all cache keys. Clients with different namespaces do not share results.")
	readTimeout := flag.Duration("read_timeout", 10*time.Second, "Timeout for reads from the server, after which they are cache misses.")
	writeTimeout := flag.Duration("write_timeout", 60*time.Second, "Timeout for writes to the server, after which they are dropped.")
	maxConns := flag.Int("max_conns", 64, "The maximum number of idle connections to keep open to the server.")
	statsInterval := flag.Duration("stats_interval", 10*time.Minute, "How often to log statistics, 0 disables.")
	flag.Parse()

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	if *remote == "" {
		fmt.Fprintln(os.Stderr, "-remote is required")
		flag.Usage()
		os.Exit(2)
	}

	backend, err := xcodecas.NewHTTPBackend(*remote, *maxConns)
	if err != nil {
		log.Fatal(err)
	}

	service := xcodecas.NewService(backend, xcodecas.Options{
		Namespace:    *namespace,
		ReadTimeout:  *readTimeout,
		WriteTimeout: *writeTimeout,
	})

	lis, err := listen(*socket)
	if err != nil {
		log.Fatal(err)
	}

	server := grpc.NewServer(
		// Compilation outputs can be large, and are sent inline.
		grpc.MaxRecvMsgSize(math.MaxInt32),
		grpc.MaxSendMsgSize(math.MaxInt32),
	)
	casv1.RegisterCASDBServiceServer(server, service)
	kvv1.RegisterKeyValueDBServer(server, service)

	if *statsInterval > 0 {
		go func() {
			for range time.Tick(*statsInterval) {
				log.Printf("stats: %s", &service.Stats)
			}
		}()
	}

	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-sigs
		log.Printf("received %s, shutting down", sig)
		stopped := make(chan struct{})
		go func() {
			server.GracefulStop()
			close(stopped)
		}()
		select {
		case <-stopped:
		case <-time.After(10 * time.Second):
			server.Stop()
		}
	}()

	log.Printf("serving the compilation caching service on %s, storing in %s", *socket, redact(*remote))
	if err := server.Serve(lis); err != nil {
		log.Fatal(err)
	}
	log.Printf("stats: %s", &service.Stats)
}

// listen listens on a unix socket at path, replacing a stale socket left
// behind by an earlier process, but not one that is in use.
func listen(path string) (net.Listener, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}

	if _, err := os.Lstat(path); err == nil {
		conn, err := net.DialTimeout("unix", path, time.Second)
		if err == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("another process is already serving on %s", path)
		}
		if err := os.Remove(path); err != nil {
			return nil, fmt.Errorf("failed to remove stale socket %s: %w", path, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	lis, err := (&net.ListenConfig{}).Listen(context.Background(), "unix", path)
	if err != nil {
		return nil, err
	}
	// Only the user running the builds may use it.
	if err := os.Chmod(path, 0o600); err != nil {
		_ = lis.Close()
		return nil, err
	}
	return lis, nil
}

// redact removes the password from a URL for logging.
func redact(rawURL string) string {
	u, err := url.Parse(rawURL)
	if err != nil {
		return rawURL
	}
	return u.Redacted()
}
