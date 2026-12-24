# TailscaleKit provenance

`TruffleTailscale` consumes a TailscaleKit XCFramework with these inputs:

| Input | Pin |
| --- | --- |
| Upstream | `https://github.com/tailscale/libtailscale.git` |
| Revision | `d1dc45d039edb7759ecbee6ba2aea0c4bca884b8` |
| Embedded Tailscale | `tailscale.com v1.106.7` (the published artifact below still embeds 1.104.1) |
| Go | `1.27.5` |
| Recorded Apple toolchain | Xcode 16.4 (16F6), Apple Swift 6.1.2, GitHub Actions macOS 15 arm64 runner |
| License | BSD-3-Clause; see `TAILSCALE-LICENSE` |

At this revision, upstream pins Tailscale 1.104.1, Go 1.27.1 and
`golang.org/x/net` 0.59.0. The tracked `libtailscale/go.mod` and
`libtailscale/go.sum` replace that dependency graph in a temporary detached
worktree. Update them there too, with the patches applied: this folder holds
no Go source, so `go mod tidy` run in it (as Dependabot does) empties both
files. The materializer requires the same
Tailscale version as the sidecar, checks the Go toolchain, builds with
`-mod=readonly -trimpath -buildvcs=false`, and verifies the Go/Tailscale
versions embedded in the resulting framework binaries.

## Patches

- `libtailscale-conn-cleanup.patch` keys connection cleanup by the Go-owned
  socket. Upstream registers each connection under its C-side descriptor,
  which `TsnetListen` closes right after passing it over `SCM_RIGHTS`. The
  next connection's socketpair reuses that number and overwrites the entry, so
  the earlier connection's cleanup never closes its `net.Conn` (7 of 8
  connections in a test). The Go-owned descriptor stays open until cleanup, so
  its number cannot be reused while the connection is alive. `newConn` returns
  the C descriptor so the added `TestConnCleanupAfterFDReuse` can drive it; the
  test fails without the fix. The same change is proposed upstream in
  [tailscale/libtailscale#69](https://github.com/tailscale/libtailscale/pull/69)
  (issue [tailscale/tailscale#21934](https://github.com/tailscale/tailscale/issues/21934));
  drop this patch once it lands.

  Upstream's framed fd-passing records (`4e3b222`, `258321b9f`) replaced
  truffle's earlier remote-address patch: each connection's remote address
  travels with its descriptor in one fixed-size record and is recorded under
  the received descriptor. The typed-DERP-ID test patch is upstream as well.
- `libtailscale-accept-handoff.patch` stops accepted connections from dying on
  their way to Swift. `TsnetListen` passes each connection's descriptor to
  `TsnetAccept` over `SCM_RIGHTS`, and upstream closes its own copy right after
  sending. Until the receiver has it, only the message holds that descriptor.
  On Darwin such a connection can arrive shut down: Swift accepts it but reads
  EOF, or waits for data that never comes. The likely cause is the kernel's
  search for unreachable descriptors, which runs when a socket closes while any
  descriptor is in flight. It is rare at normal priority and common at
  background priority, and it made upstream's `TestGetRemoteAddr` flaky. The
  patch keeps our copy open until `TsnetAccept` has received its own; each
  record now starts with a transfer ID that says which copy to close. Closing
  the listener closes the copies nobody received.
  `TestAcceptWhileDescriptorsAreCollected` fails without the fix.
- `libtailscale-peer-notifications.patch` exposes the upstream `peerChanges`
  and `noNetMap` watch options to Swift. Truffle subscribes to peer deltas
  and refreshes LocalAPI status on each notification. This keeps discovery
  reactive when Tailscale no longer emits full network maps on iOS.
- `libtailscale-ipn-stream-recovery.patch` reports unexpected successful EOF
  after queued notifications have drained. The consumer can restart the
  indefinite watch even when Tailscale closes it without a transport error.
  Cancellation stops the underlying URLSession, and stale completion
  callbacks cannot interrupt a replacement watch. The materializer runs
  URLSession regression tests against these exact patched Swift sources.
- `libtailscale-client-log-upload.patch` lets an app turn off the upload of
  the node's client logs to Tailscale, as the sidecar's `clientLogUpload:
  false` does. tsnet's logger has no option for it: it skips its upload only
  in a test binary. So `tailscale_set_client_log_upload` throws the two
  process-wide switches the control server's `DisableLogTail` throws,
  `logtail.Disable()` and `envknob.SetNoLogsNoSupport()`, before the server
  starts, and refuses a started server. `tailscale_client_log_upload` reports
  the process's state. TailscaleKit applies `Configuration.clientLogUpload`
  (default `true`) before `tailscale_start` and reports
  `TailscaleNode.clientLogUpload`. `TestClientLogUploadSwitch` drives the C API
  against the local test coordination server; `TestClientLogUploadOffStopsLogtail`
  checks, in a child process because the switches cannot be undone, that
  logtail sends nothing once they are thrown.

| Input file | SHA-256 |
| --- | --- |
| `libtailscale-conn-cleanup.patch` | `4b473188ad1c7149769b97d19347812802cf07d7a62f98e145b6cb99f2308ace` |
| `libtailscale-accept-handoff.patch` | `a9a793fc96a0ad7b52389a99609ab3feebfe7ee53ca4541a79cd5e56c292b980` |
| `libtailscale-peer-notifications.patch` | `23be455e4c2b1637a276c5574d5e976d1c2c1f23ac5e21418e9b6f2db8fe96bf` |
| `libtailscale-ipn-stream-recovery.patch` | `9bc20231b7e8dc81e0a09ddd178e7a6b45396882663ba57d42a0c3bb89c0bb22` |
| `libtailscale-client-log-upload.patch` | `39cb8f97c6d269a1832c85178a6f5a0f57fd23a479cb6497f44029549b775bfe` |
| `libtailscale/go.mod` | `2eb1a6d757daac52c31f5af533b98dda6c52ba901d0084044c881a72a516ce1b` |
| `libtailscale/go.sum` | `30f254cc9fdafc5cca4eeb93d5eaf47d9ef2606521b0dcd71710e0acbcf17c3a` |

## Published artifact

The December 2026 [apple-tests source build](https://github.com/vibecook-dev/truffle/actions/runs/49447126608/job/152211073215)
uses Go 1.27.5 and `golang.org/x/net` 0.64.0 for the HTTP and
network dependency security updates. The upstream revision, Tailscale version
and patch set are unchanged. The build ran the patched Go packages under the
race detector, Swift stream tests, 121 Swift package tests and the iOS device,
simulator and example-app builds. The security audit found no reachable
vulnerabilities in either Go graph.

The [dependency release](https://github.com/vibecook-dev/truffle/releases/tag/tailscalekit-d1dc45d0-ts1.104.1-go1.27.5)
ships the exact CI archive built from
[`287e6dda0e185c58df1f5e229c7b1e5caabf39d3`](https://github.com/vibecook-dev/truffle/commit/287e6dda0e185c58df1f5e229c7b1e5caabf39d3).
Its SHA-256 matches the build log, GitHub asset digest and a fresh public
download. Both slices include the reviewed privacy manifest and Swift
interfaces. The root `Package.swift` pins the public URL and checksum.
The release also includes the patched source archive and `provenance.json`.

| Field | Value |
| --- | --- |
| Release tag | `tailscalekit-d1dc45d0-ts1.104.1-go1.27.5` |
| Asset | `TailscaleKit.xcframework.zip` |
| SwiftPM checksum | `c031868b838c12dee55cefe4a84c9b82cb48446f5bbc84219e283213e37724e1` |
| Patched source archive | `10b0a158d853eb7108bea71b9f74a0700712378d4f51284ce36ec63685c5b597` |
| Device binary | `df87e8fea1ab79a61d2b5f1eadb612cbc2761a91e52aa59791b077d25528f7e2` |
| Simulator binary | `a92dcbdab798ab91ea264101837dce9687227481dccee6c83d09edc942c96f67` |

The previous artifact, `tailscalekit-d1dc45d0-ts1.104.1-go1.27.4` (checksum
`0aef708648f154abd771b239193cd13acdec4a5c906f6edad7542c74fad4af12`), stays
published for rollback.

The artifact key includes the wrapper revision, embedded Tailscale version,
and Go toolchain. A wrapper revision alone is insufficient because its Go
dependency is maintained here separately. Use a new tag suffix if the patch
set or Apple build toolchain changes. Never overwrite an existing release
asset: SwiftPM caches and downstream manifests pin those exact bytes.

## Rebuilding

Install the recorded Go version on `PATH`, then from the repository root:

```sh
TAILSCALE_RUN_TESTS=1 apple/scripts/materialize-tailscalekit.sh
```

The script requires full Xcode; set `DEVELOPER_DIR` if it is installed at a
different path. Without a local Xcode, use CI: the `apple-tests` source build
uploads the archive it validated, and a dependency release can publish that
archive unchanged. `TAILSCALE_RUN_TESTS=1` runs the patched C-binding tests with
the race detector against a local test coordination server, followed by the
Swift IPN stream tests in `Tests/TailscaleKitRegression`. The latter compile
the source being built rather than resolving an existing framework. CI
enables both suites. Endpoint normalization and identity address comparisons
are covered by the regular `TruffleTailscaleTests` SwiftPM target on macOS.

The source cache is keyed by revision, so an upgrade does not modify an older
checkout. The source revision and clean-tree checks remain mandatory. The
framework includes the reviewed privacy manifest in both slices and is
ignored by Git. Different toolchains or build paths can change archive bytes;
recompute the checksum for the archive that is actually published.

See [the upgrade procedure](../../docs/tailscale-upgrade.md) for validation,
publication order, and rollback.
