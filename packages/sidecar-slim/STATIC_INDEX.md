# Sealed static releases (sidecar protocols 16 and 17)

Use this opt-in directory route for an immutable release with identity and Brotli files. The publishing host must verify the release and pin its index before handing it to Truffle. It must retain the release and its objects while the route or any draining request still references them.

## Upgrade and route configuration

Upgrade both truffle-core and the sidecar. **Rust source migration** is required for `ProxyRoute` struct literals. Add both `static_index_sha256: None` and `vault_lease: None` to keep ordinary directory or URL behavior. Existing serialized routes that omit these fields keep their behavior.

For an indexed directory set `static_index_sha256: Some(digest)`, using the lowercase SHA-256 of the **exact bytes** of `.vf-index.json`. The corresponding route JSON uses `staticIndexSha256`. Both add and update require sidecar protocol 16 or later. Never retry a refused indexed mount as a plain directory or trust a digest supplied by site content. Existing headers, login checks and public-route restrictions apply. The caller must protect the integrity of the directory path and the binding between its pinned digest and the authorized release.

A plain directory route never inspects an index. An indexed route never falls back to directory serving. Mount a private directory containing only the index and hidden objects. Keep the project, metadata, keys and backing repository elsewhere.

## Directory layout

```text
<release>/
    .vf-index.json
    .vf-objects/<64 lowercase hex digits of stored SHA-256>
```

Objects may be hard links to verified immutable payloads. The same physical file can back multiple logical paths. The HTTP server receives no path into the publisher's global object repository.

An example index for a single empty file follows.

```json
{
  "version": 1,
  "files": [
    {
      "path": "index.html",
      "mediaType": "text/html; charset=utf-8",
      "encoding": "identity",
      "rawSize": 0,
      "storedSize": 0,
      "rawSha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855",
      "storedSha256": "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"
    }
  ]
}
```

- Use a UTF-8 JSON index up to 16 MiB and 1 to 5,000 files. Each representation is limited to 64 MiB per file and 256 MiB per release.
- Supply a unique slash-separated relative path up to 1,024 UTF-8 bytes. Exclude dot segments, hidden names, backslashes, colons, controls and file/directory conflicts. The exact segment `.well-known` is the only hidden-name exception. The publisher is responsible for cross-platform name portability.
- Set `encoding` to `identity` or `br`. For Brotli, use standard streams without a dictionary. Supply lengths and SHA-256 digests for the uncompressed original and the exact stored stream. Optional `rawBlake3` and `storedBlake3` are publisher metadata. Truffle checks their hex syntax and uses SHA-256 for verification.
- If `mediaType` is omitted or empty, the sidecar infers it from the logical extension with an `application/octet-stream` fallback. An explicit media type avoids differences between host MIME registries.

## Serving and recovery

The sidecar checks the pinned index when binding a route. Each request opens a named object under the scoped root, reads its exact bytes into a bounded private buffer, and verifies the stored length and digest before processing validators. It verifies the decoded bytes the first time a Brotli entry is served and whenever a client needs the original. A missing or damaged object returns 503, including on conditional requests. SPA fallback is allowed only for valid, unlisted names. An explicit fallback must be listed in the index. The server also resolves directory requests to `index.html`.

Over TLS the sidecar can serve `br` directly when explicitly accepted. Otherwise it serves identity if allowed or returns 406. It varies responses by `Accept-Encoding` and generates a strong ETag per response representation and serving policy. A matching identity GET can use byte ranges. HEAD and selected Brotli responses ignore ranges. Public responses use `no-store` and private responses require revalidation.

Run `go test -run '^TestStaticIndex' .` in this directory. Set `VF_STATIC_FIXTURE` to a publisher-generated release directory to exercise its files over loopback TLS. The fixture must include `index.html` and at least one entry of each encoding.

## Managed vault routes

Sidecar protocol 17 adds an optional asynchronous dependency on the owning daemon for directory and HTTP routes. A route carrying `vaultLease` (Rust `vault_lease: Some(grant)`) requires v17 on both add and update. An older sidecar would ignore the field. The owner must replace the table with a new grant whenever its policy changes and withdraw grants before shutdown. The existing caller and public access checks still apply.

The value is `v1.<loopback port>.<Ed25519 public key hex>.<32-byte grant ID hex>`. After checking the caller, the sidecar sends the bytes `VFL1` followed by the grant ID and a new 32-byte cryptographic nonce to IPv4 loopback. The daemon signs the complete 68-byte frame only while the grant and vault are current. At most 128 challenges run concurrently, each with a 1.5 second deadline. Invalid, unavailable and overloaded grants return an uncached 503. Upgrades are unsupported on these routes. Writes and flushes recheck after one second and a failed recheck aborts further delivery. Already buffered bytes cannot be recalled. The lease binds the live route table to its owner. It does not verify the file contents or replace the pinned index.
