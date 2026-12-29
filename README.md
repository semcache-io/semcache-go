# Semcache Go SDK

[![CI](https://github.com/semcache-io/semcache-go/actions/workflows/ci.yml/badge.svg)](https://github.com/semcache-io/semcache-go/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/semcache-io/semcache-go.svg)](https://pkg.go.dev/github.com/semcache-io/semcache-go)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue.svg)](LICENSE)

Official, zero-dependency Go SDK for [Semcache](https://semcache.io) — semantic and exact response caching for LLM, RAG, and AI agent workloads.

- **Zero external dependencies** — built exclusively on the Go 1.24+ standard library (`net/http`, `crypto/aes`, `crypto/cipher`, `crypto/hkdf`, `iter`, `context`).
- **Two clean layers** — low-level plumbing on `*Client` covering all public data-plane endpoints (including Golden Lock governance and bundle metadata), plus ergonomic porcelain (`*Cache`, `*Bundle`, fail-open `GetOrSet`, Go 1.24 `iter.Seq2` auto-pagination, bounded concurrent `DeleteBundles`, and deterministic `BundleVersion` / `BundleVersionFromManifest` hashing).
- **Client-side AES-256-GCM encryption** — encrypt answers locally before they leave your process, with seamless key rotation via `*Keyring`.
- **Resilient by default** — bounded retries with full-jitter backoff and `Retry-After` support, redirect blocking so bearer tokens never leak, and fail-open read-through caching.

## Installation

Requires **Go 1.24** or newer.

```bash
go get github.com/semcache-io/semcache-go@latest
```

## Copyable Prompt for Your AI Coding Agent

Paste this into Claude Code, Cursor, Codex, or your coding agent to integrate `semcache-go` cleanly into a Go service:

```text
Integrate the official Semcache Go SDK (`github.com/semcache-io/semcache-go`, package `semcache`) to cache our repetitive LLM/RAG answers:

1. Add `github.com/semcache-io/semcache-go@latest` (zero external dependencies, Go 1.24+).
2. Read `SEMCACHE_API_KEY` and `SEMCACHE_CACHE_ID` from environment variables (and optional `SEMCACHE_REGION` or `SEMCACHE_ENCRYPTION_KEY`); never hardcode keys.
3. Construct one shared `*semcache.Client` with `semcache.NewClient(semcache.WithAPIKey(...))`, bind a `*semcache.Cache` via `client.Cache(cacheID, semcache.WithDefaultTTL(...))`, and scope documents with `cache.Bundle(bundleID, bundleVersion)`.
4. Wrap our LLM call with `bundle.GetOrSet(ctx, question, func(ctx context.Context) (semcache.ProducedAnswer, error) { ... })` so cache hits return immediately and transient errors fail open to the producer callback.
5. For RAG or document Q&A, compute a deterministic version with `semcache.BundleVersion([]semcache.BundlePart{...})` whenever source documents change instead of overwriting old versions in place.
6. Set `Uncacheable: true` on `semcache.ProducedAnswer` for errors, fallback text, or user-private data that must not be shared across callers.
7. Respect SDK invariants: pass either `WithRegion` or `WithEndpoint` (never both), and either `ExpireInSeconds` or `ExpireAt` (never both). Inspect `*semcache.Error` with `errors.As` and do not swallow `ErrorUnauthorized`, `ErrorForbidden`, or `ErrorWrongRegion`.
8. Add tests covering hit, miss + store, `Uncacheable: true`, and graceful degradation, then run `go test -race ./...`.
```

## Quickstart

```go
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/semcache-io/semcache-go"
)

func main() {
	ctx := context.Background()

	client, err := semcache.NewClient(
		semcache.WithAPIKey(os.Getenv("SEMCACHE_API_KEY")),
		// Optional: target a specific region (e.g. "eu-central-1").
		// semcache.WithRegion("eu-central-1"),
	)
	if err != nil {
		log.Fatal(err)
	}

	// Scope to a cache with a 24-hour default TTL.
	cache, err := client.Cache(
		os.Getenv("SEMCACHE_CACHE_ID"),
		semcache.WithDefaultTTL(24*time.Hour),
	)
	if err != nil {
		log.Fatal(err)
	}

	// Pin a versioned document bundle.
	ver := semcache.BundleVersion([]semcache.BundlePart{
		{Name: "q1-report.md", Content: []byte("Q1 GAAP revenue was $42.5M.")},
	})
	doc := cache.Bundle("docs/q1-2026.pdf", ver)

	// Fail-open read-through lookup: returns sub-100ms hits, calls your LLM on
	// misses or transient errors, and stores the fresh answer best-effort.
	outcome, err := doc.GetOrSet(ctx, "What was Q1 revenue?", func(ctx context.Context) (semcache.ProducedAnswer, error) {
		answer := "$42.5M GAAP" // Replace with your LLM/RAG call.
		return semcache.ProducedAnswer{Answer: answer}, nil
	})
	if err != nil {
		log.Fatal(err)
	}

	fmt.Printf("hit=%v degraded=%v stored=%v answer=%q\n",
		outcome.Hit, outcome.Degraded, outcome.Stored, outcome.Answer)
}
```

## Client-Side AES-256-GCM Encryption

On encrypted caches, answers are encrypted locally with AES-256-GCM and bound to `(cache_id, bundle_id, bundle_version, question)`. Your keys never leave your application, and Semcache never receives decrypted answer text. Semcache still sees question text, bundle IDs, versions, encrypted answer size, and a per-cache equality digest (used to check whether two answers in the same cache match without reading them).

```go
// Generate a new 32-byte key (store securely in your secret manager).
keyB64, err := semcache.GenerateKeyBase64()
if err != nil {
	log.Fatal(err)
}

// Supply the active key plus any previous keys for seamless rotation.
keyring, err := semcache.NewKeyringFromBase64(keyB64 /*, previousKeyB64 */)
if err != nil {
	log.Fatal(err)
}

client, err := semcache.NewClient(
	semcache.WithAPIKey(os.Getenv("SEMCACHE_API_KEY")),
	semcache.WithKeyring(keyring),
)

// Or attach a distinct keyring per cache handle:
cache, err := client.Cache(cacheID, semcache.WithCacheKeyring(keyring))
```

When comparing versions with `Diff` on an encrypted cache, the SDK decrypts both sides locally and recomputes `AnswerChanged` from the decrypted answers.

## Auto-Pagination (`iter.Seq2`)

Walk all entries, bundles, or bundle versions across cursor pages with standard Go 1.24 `range` loops. Breaking out of the loop stops fetching immediately.

```go
for entry, err := range doc.IterEntries(ctx, semcache.WithIncludeAnswers(true)) {
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(entry.Question, entry.Revision)
}

for bundle, err := range cache.IterBundles(ctx, semcache.ListBundlesRequest{Match: "docs/*"}) {
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(bundle.BundleID, bundle.EntryCount)
}

for version, err := range doc.IterVersions(ctx) {
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(version.BundleVersion, version.FirstSeenAt)
}
```

## Comparing Bundle Versions & Bulk Invalidation

```go
// Compare cached answers between two document snapshots.
diff, err := doc.Diff(ctx, "v1", "v2", "What was Q1 revenue?")
if err != nil {
	log.Fatal(err)
}
if diff.AnswerChanged != nil && *diff.AnswerChanged {
	fmt.Println("Answer changed between v1 and v2")
}

// Switch a bundle handle to a new version without mutating the original handle.
docV2 := doc.Version("v2")
_ = docV2

// Delete many bundles concurrently with a bounded worker pool.
results := cache.DeleteBundles(ctx, []string{"docs/old-1.pdf", "docs/old-2.pdf"}, 8)
for _, r := range results {
	if r.Err != nil {
		log.Printf("failed to delete %s: %v", r.BundleID, r.Err)
	}
}
```

## Error Handling & Regions

All API and transport failures return a structured `*semcache.Error` inspectable with `errors.As`:

```go
var se *semcache.Error
if errors.As(err, &se) {
	if se.Kind == semcache.ErrorWrongRegion {
		fmt.Printf("cache lives in region %s (%s)\n", se.Region, se.Endpoint)
	}
	if se.HasRetryAfter {
		fmt.Printf("retry after %s\n", se.RetryAfter)
	}
}
```

Discover available regions and endpoints with `client.ListRegions(ctx)`.

For multi-region applications connecting through the global endpoint (`https://api.semcache.io`), opt in with `semcache.WithFollowRegionRedirects(true)` to automatically follow verified regional `421` redirects (at most once per call) and cache the resolved endpoint per `cacheID` on the client:

```go
client, err := semcache.NewClient(
	semcache.WithAPIKey(os.Getenv("SEMCACHE_API_KEY")),
	semcache.WithFollowRegionRedirects(true),
)
```

## Low-Level Plumbing API

`*Client` exposes the public data-plane endpoints with full `context.Context` support (and scoped equivalents on `*Cache` and `*Bundle`):

| Method | Endpoint |
|---|---|
| `ListRegions(ctx)` | `GET /v1/regions` |
| `Get(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/get` |
| `Set(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/set` |
| `Delete(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/delete` |
| `DeleteIfRevision(ctx, cacheID, req, rev)` | `POST /v1/caches/{cache_id}/delete` (guarded by `if_revision`) |
| `DeleteVersion(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/delete-version` |
| `DeleteBundle(ctx, cacheID, bundleID)` | `POST /v1/caches/{cache_id}/delete-bundle` |
| `Diff(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/diff` |
| `ListEntries(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/entries` |
| `ListBundles(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/bundles` |
| `UpsertBundleMetadata(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/bundles/metadata` |
| `BundleVersions(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/versions` |
| `GoldenLock(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/golden-lock/lock` |
| `GoldenApprove(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/golden-lock/approve` |
| `GoldenUnlock(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/golden-lock/unlock` |
| `GoldenFreeze(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/golden-lock/freeze` |
| `GoldenUnfreeze(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/golden-lock/unfreeze` |
| `GoldenStatus(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/golden-lock/status` |
| `GoldenList(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/golden-lock/list` |
| `GoldenReview(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/golden-lock/review` |
| `GoldenHistory(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/golden-lock/history` |
| `GoldenCopyVersion(ctx, cacheID, req)` | `POST /v1/caches/{cache_id}/golden-lock/copy-version` |

Conditional writes (`OnlyIfNew`, `IfMatch`, `IfRevision`) and guarded deletes (`DeleteIfRevision`) are validated client-side and are never retried automatically.

## Development

```bash
gofmt -l .
go vet ./...
go test -race -v ./...
```

## Official Semcache Packages

| Package | Registry | Repo |
|---|---|---|
| TypeScript SDK (`@semcache/sdk`) | [npm](https://www.npmjs.com/package/@semcache/sdk) | [semcache-io/semcache-typescript](https://github.com/semcache-io/semcache-typescript) |
| Python SDK (`semcache-sdk`) | [PyPI](https://pypi.org/project/semcache-sdk/) | [semcache-io/semcache-python](https://github.com/semcache-io/semcache-python) |
| Rust SDK (`semcache-sdk`) | [crates.io](https://crates.io/crates/semcache-sdk) | [semcache-io/semcache-rust](https://github.com/semcache-io/semcache-rust) |
| Go SDK (`semcache-go`) | [pkg.go.dev](https://pkg.go.dev/github.com/semcache-io/semcache-go) | [semcache-io/semcache-go](https://github.com/semcache-io/semcache-go) |
| MCP Server (`@semcache/mcp`) | [npm](https://www.npmjs.com/package/@semcache/mcp) | [semcache-io/semcache-mcp](https://github.com/semcache-io/semcache-mcp) |

Documentation: [semcache.io/docs](https://semcache.io/docs)

## License

MIT — Copyright (c) 2026 Oonga Studio LTD. See [LICENSE](LICENSE).
