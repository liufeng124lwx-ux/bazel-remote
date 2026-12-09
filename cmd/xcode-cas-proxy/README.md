# xcode-cas-proxy

A local proxy that lets Xcode's compilation caching use a bazel-remote server
as its remote cache.

Xcode (clang with `COMPILATION_CACHE_REMOTE_SERVICE_PATH`) talks to the LLVM
compilation caching service: gRPC over a unix socket, with the `KeyValueDB` and
`CASDBService` services from `genproto/compilation_cache_service/proto`. The
proxy runs on every developer and CI machine. It implements that service and
stores the data in bazel-remote over HTTP:

| Xcode | bazel-remote |
|---|---|
| CAS object (data plus references) | `/cas/<sha256 of record>`, zstd-compressed in transit |
| Key-value entry | `/ac/<sha256("xcode-cas-kv/v1", namespace, key)>` |

The bazel-remote server must run with `--disable_http_ac_validation`. ccache's
bazel layout needs that flag too, so one server can serve both ccache and Xcode.
Their keys never collide.

## Failure behavior

clang fails the compilation when the caching service returns an error.
For that reason the proxy never passes a bazel-remote problem on to clang:

- If a read fails (timeout, 5xx, server unreachable), clang sees a cache miss
  and compiles the file itself.
- If a write fails, the proxy drops it. clang still gets the object ID.
- After 5 consecutive failures, the proxy skips the server for 30 seconds, so an
  offline laptop does not wait for a timeout on every file.

**If the proxy is not running, clang fails with "caching backend error".**
`install.sh` installs the proxy as a LaunchAgent that starts at login and is
restarted within about 1s if it exits.

## Install

```sh
go build -o xcode-cas-proxy ./cmd/xcode-cas-proxy
./cmd/xcode-cas-proxy/install.sh --binary ./xcode-cas-proxy --remote http://cache.example.com:8080
```

Then add these build settings in Xcode (or an xcconfig file):

```
COMPILATION_CACHE_ENABLE_CACHING = YES
COMPILATION_CACHE_REMOTE_SERVICE_PATH = $(HOME)/Library/Caches/xcode-cas-proxy/cas.sock
```

The proxy logs to `~/Library/Logs/xcode-cas-proxy.log`, including hit and miss
statistics every 10 minutes.

To uninstall, run `install.sh --uninstall`, then remove the build settings.

Use `--namespace` to keep separate caches on the same server, for example per
team, or to start over with an empty cache.
