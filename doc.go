// Package semcache provides an idiomatic, zero-dependency Go client for the
// Semcache semantic and exact response caching API (https://semcache.io).
//
// The package is organized into two layers:
//
//   - Plumbing: [Client] exposes the full public API surface with bounded retries,
//     RFC 9457 error decoding, regional routing, and transparent client-side
//     AES-256-GCM encryption via [Keyring].
//   - Porcelain: Scoped [*Cache] and [*Bundle] handles, fail-open [Client.GetOrSet]
//     caching, Go 1.24 [iter.Seq2] auto-paginating iterators, bounded concurrent
//     [Client.DeleteBundles], and deterministic [BundleVersion] hashing.
//
// A [Client], [*Keyring], [*Cache], and [*Bundle] are immutable after construction
// and safe for concurrent use by multiple goroutines.
package semcache
