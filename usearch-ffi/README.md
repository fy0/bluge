# Bluge vector engine native adapter

This crate exposes the USearch vector engine through a stable C ABI. USearch
owns HNSW construction, search, updates, compaction, distance calculation, and
serialization. Bluge owns document mapping, filtering, hybrid search, and the
embedded zapx vector section.

The Go module does not invoke Cargo, a C++ compiler, or cgo during `go build`.
Native libraries are built independently by GitHub Actions and loaded at
runtime. All supported Go integrations use `purego` and remain compatible with
`CGO_ENABLED=0`. To omit `purego` entirely (for example, to produce fully static
`CGO_ENABLED=0` Linux ELF binaries for Alpine/musl or `scratch` images without
glibc dynamic-linker dependencies), build with `-tags no_usearch`.

## Implementation boundary

USearch is a C++ engine. Its official Rust crate packages the C++ sources,
Rust API, and Cargo build integration; it is not a Rust reimplementation of
the search algorithm. This adapter depends on that crate and adds the stable
`bluge_usearch_*` C ABI consumed by Bluge.

The Rust layer handles ownership and error conversion outside the search hot
loop. Vector data and result buffers cross the boundary without per-element
translation. Allowlist and exclusion queries pass ascending, unique keys from
Go. Rust's predicate uses binary search directly on that slice without a heap
allocation. An empty exclusion list is an unfiltered search.

Row-major additions and key removals cross the ABI in batches. Each addition
call carries at most 4096 rows and roughly 4 MiB of float32 values.

Bluge requires ABI 5 and resolves the required symbols at load time. Each
index reserves 64 native search contexts. A semaphore bounds concurrent calls
to that count; operations that change native storage acquire every permit.

Index creation accepts `F32`, `F16`, `BF16`, and `I8` storage; Go defaults to
`F32`. Input and query vectors remain float32, and loading uses the scalar kind
recorded in the serialized index, regardless of the current creation options.
`bluge_usearch_index_view_buffer` opens a read-only view without copying the
serialized graph or vector data. The caller must keep the bytes valid and
unchanged until after destroying the view. There is no path-based view entry
point; Collection supplies its own read-only file mapping.

USearch 2.26.6 reindexes its live key lookup and free-slot queue directly inside
`compact()`, so `bluge_usearch_index_compact` compacts in place without an extra
in-memory serialization reload.

## Loading from Go

The shared Go binding uses `purego.RegisterLibFunc` for typed C calls on every
supported platform. Only opening and closing the native library differs:
Windows delegates to `LoadLibrary`, while Linux and macOS delegate to
`purego.Dlopen`. This is the same thin platform boundary used by zvec's pure-Go
binding; Bluge does not implement a PE, ELF, or Mach-O loader.

`WithLibraryPath` is authoritative when set. Otherwise Bluge checks
`BLUGE_USEARCH_LIBRARY_PATH`, the Go executable's directory, and finally the
operating system's native library search path. Deployment should normally put
the matching library beside the main executable. The process working directory
is not the placement contract.

## GitHub Actions artifacts

The `Vector Engine Native Libraries` workflow builds the following 64-bit
artifacts:

| Artifact | Runner architecture | Native library |
| --- | --- | --- |
| `vector-engine-windows-amd64` | Windows x86-64 | `vector_engine.dll` |
| `vector-engine-windows-arm64` | Windows ARM64 | `vector_engine.dll` |
| `vector-engine-linux-amd64` | Linux x86-64 | `libvector_engine.so` |
| `vector-engine-linux-arm64` | Linux ARM64 | `libvector_engine.so` |
| `vector-engine-darwin-amd64` | macOS x86-64 | `libvector_engine.dylib` |
| `vector-engine-darwin-arm64` | macOS ARM64 | `libvector_engine.dylib` |

Each artifact also contains `manifest.json` and a SHA256 file. The manifest
records the Bluge version, source commit, adapter and ABI versions, resolved
USearch version, Rust target, runtime model, and compiled/runtime-available
SIMD families. Tagged Bluge builds also include the repository's Apache-2.0
license.

Branch and pull-request builds remain temporary Actions artifacts. Pushing a
semantic Bluge tag such as `v0.6.0` publishes the corresponding GitHub Release:
when the native `usearch-ffi` source tree (`Cargo.toml`, `Cargo.lock`,
`rust-toolchain.toml`, `src/`, `include/`) has changed since the last release,
the workflow rebuilds all six native libraries and validates them before
publishing; when the native source tree is unchanged, the workflow re-runs the
`CGO_ENABLED=0` Go test suite against the reused Linux native library and
publishes the release with the verified ABI 5 archives from the matching
previous release (a full rebuild can always be forced via `workflow_dispatch`).
Release assets use names such as `vector-engine-abi5-windows-amd64.zip` and are
accompanied by a single `SHA256SUMS` file. GitHub also provides the normal
source archives for the Go module in the same release.

32-bit Windows, 32-bit Linux, and 32-bit ARM are intentionally unsupported.

There is exactly one native library for each OS/architecture pair. Windows is
built with the matching official LLVM 22.1.8 Windows package for the MSVC ABI,
Linux with GCC 13, and macOS (`x86_64-apple-darwin` and `aarch64-apple-darwin`)
cross-compiled on Ubuntu 24.04 with `cargo-zigbuild` and `MacOSX15.5.sdk`
(verified statically via `llvm-objdump` and `llvm-nm` plus `GOOS=darwin` Go
cross-compilation). All targets use Rust 1.90.0.

## Runtime requirements

Windows artifacts use the MSVC ABI and dynamically link the Microsoft Visual
C++ Redistributable 2015-2022 (14.x). Linux artifacts target glibc and use the
system C++ runtime. macOS artifacts use the system C++ runtime supplied by
macOS.

NumKong is enabled on every supported target. Its scalar fallback is always
present, while architecture-specific kernels are selected at runtime inside
that one library. Baseline, SSE, AVX, AVX2, and other ISA families are not
packaged as separate downloads.

## Versioning

Bluge tags version the Go module. The pre-vector `master` commit is tagged
`v0.5.0` only as a version marker; no files or release automation are added
retroactively to that commit. After the native vector-search branch is merged
into the same `master`, the resulting commit is tagged `v0.6.0`. Starting with
`v0.6.0`, the tag workflow also publishes the matching optional native assets.
The minor increment reflects new public vector APIs in a pre-1.0 module.

The native adapter and its dependencies retain independent compatibility
identifiers inside `manifest.json`. `Cargo.toml` versions the adapter,
`Cargo.lock` pins the exact USearch dependency compiled into an artifact, and
`bluge_usearch_abi_version` identifies the C contract. The current release uses
adapter 0.1.0, USearch 2.26.6, and ABI 5. Any other ABI version is rejected
before opening an index.
