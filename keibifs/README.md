# keibifs

keibifs is the file system layer of KeibiDrop: one Go interface over FUSE and FSKit.
Package `fuse` keeps the API of [cgofuse](https://github.com/winfsp/cgofuse). A file
system written for cgofuse builds against keibifs after you change the import path.

## Backends

| Platform | Default backend | Other backend |
|---|---|---|
| Linux, FreeBSD, NetBSD, OpenBSD | libfuse: FUSE2, or FUSE3 with the build tag `fuse3` | |
| Windows | WinFsp | |
| macOS | macFUSE or FUSE-T | FSKit on macOS 27 and later: `-o backend=fskit` |

With `-o backend=fskit`, the module in `fskit/` must be installed and switched on in
System Settings > General > Login Items & Extensions > File System Extensions. When the
module is off, Mount returns false. The module leaves access checks to the kernel, which
uses the cached mode, uid and gid. With `-o fskit_access`, the module checks access on
every call instead.

On an FSKit mount:

- `Notify` drops what the kernel cached of a path (macOS 27). `NotifyErrno` gives the
  reason when the call fails.
- `Getcontext` returns the uid and gid of the process, because FSKit calls carry no
  caller identity.

## Layout

- `fuse/`: the package. The FUSE hosts come from cgofuse (`host.go`, `host_cgo.go`,
  `host_nocgo_windows.go`). The FSKit host is in the `fskit_*.go` files.
- `internal/fskit/`: the shared memory between the module and the Go process.
- `schema/`, `cmd/kfsgen/`, `wire/`: the request layouts. `wire/` and
  `fskit/gen/kfs_wire.h` are generated files:
  `go run ./cmd/kfsgen -schema schema -out wire -c fskit/gen/kfs_wire.h`.
- `fskit/`: the module and its host app, in Objective-C. `make -C fskit` builds them. It
  needs the macOS 27 SDK and a Developer ID certificate with the FSKit entitlement.
- `cmd/kfsinvalidate/`: a check of the FSKit cache invalidation.
- `examples/`: the cgofuse examples.

## Licence

The files that come from cgofuse keep its MIT licence: see `LICENSE.txt` and the notice
in each file. The other files are AGPL-3.0-only: see `LICENSE`.
