package semcache

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
)

// Cache is a scoped handle bound to a single cache ID, optional per-cache
// Keyring, and optional default TTL. It is immutable and safe for concurrent
// use across goroutines.
type Cache struct {
	client                 *Client
	cacheID                string
	keyring                *Keyring
	defaultExpireInSeconds uint64
}

// Cache returns a scoped handle bound to cacheID.
func (c *Client) Cache(cacheID string, opts ...CacheOption) (*Cache, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	cfg := cacheConfig{}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.err != nil {
		return nil, cfg.err
	}

	keyring := c.keyring
	if cfg.hasKeyring {
		keyring = cfg.keyring
	}
	return &Cache{
		client:                 c,
		cacheID:                cacheID,
		keyring:                keyring,
		defaultExpireInSeconds: cfg.defaultExpireInSeconds,
	}, nil
}

// ID returns the bound cache ID.
func (c *Cache) ID() string {
	return c.cacheID
}

// String redacts client credentials and encryption keys when formatting a Cache.
func (c Cache) String() string {
	return fmt.Sprintf("Cache{cacheID:%q, hasKeyring:%t, defaultExpireInSeconds:%d}", c.cacheID, c.keyring != nil, c.defaultExpireInSeconds)
}

// GoString redacts client credentials and encryption keys for %#v formatting.
func (c Cache) GoString() string {
	return c.String()
}

// LogValue redacts client credentials and encryption keys when logging a Cache with log/slog.
func (c Cache) LogValue() slog.Value {
	return slog.GroupValue(
		slog.String("cache_id", c.cacheID),
		slog.Bool("has_keyring", c.keyring != nil),
		slog.Uint64("default_expire_in_seconds", c.defaultExpireInSeconds),
	)
}

// Get looks up matching entries in this cache.
func (c *Cache) Get(ctx context.Context, req GetRequest) (*GetResponse, error) {
	return c.client.getWithConfig(ctx, c.cacheID, req, c.keyring, c.client.callTimeout)
}

// Set stores an entry in this cache. When neither req.ExpireInSeconds nor
// req.ExpireAt is set, the cache handle's default TTL is applied if configured.
func (c *Cache) Set(ctx context.Context, req SetRequest) (*SetResponse, error) {
	if req.ExpireInSeconds == 0 && req.ExpireAt == nil && c.defaultExpireInSeconds > 0 {
		req.ExpireInSeconds = c.defaultExpireInSeconds
	}
	return c.client.setWithConfig(ctx, c.cacheID, req, c.keyring)
}

// GetOrSet performs a fail-open read-through lookup on this cache, using this
// cache's keyring and default TTL.
func (c *Cache) GetOrSet(
	ctx context.Context,
	req GetOrSetRequest,
	produce func(context.Context) (ProducedAnswer, error),
) (GetOrSetOutcome, error) {
	return c.client.getOrSetWithConfig(ctx, c.cacheID, req, c.keyring, c.defaultExpireInSeconds, produce)
}

// Delete deletes a single entry from this cache.
func (c *Cache) Delete(ctx context.Context, req DeleteRequest) (*DeleteResponse, error) {
	return c.client.Delete(ctx, c.cacheID, req)
}

// DeleteBundle deletes all versions and entries for bundleID in this cache.
func (c *Cache) DeleteBundle(ctx context.Context, bundleID string) (*DeleteBundleResponse, error) {
	return c.client.DeleteBundle(ctx, c.cacheID, bundleID)
}

// DeleteBundles deletes multiple bundles concurrently in this cache.
func (c *Cache) DeleteBundles(ctx context.Context, bundleIDs []string, concurrency int) []DeleteBundlesResult {
	return c.client.DeleteBundles(ctx, c.cacheID, bundleIDs, concurrency)
}

// Diff compares answers for a question across two versions of a bundle in this cache.
func (c *Cache) Diff(ctx context.Context, req DiffRequest) (*DiffResponse, error) {
	return c.client.diffWithConfig(ctx, c.cacheID, req, c.keyring)
}

// ListEntries returns one page of active entries in this cache.
func (c *Cache) ListEntries(ctx context.Context, req ListEntriesRequest) (*ListEntriesResponse, error) {
	return c.client.listEntriesWithConfig(ctx, c.cacheID, req, c.keyring)
}

// IterEntries returns an auto-paginating Go 1.24 iterator over entries in this cache.
func (c *Cache) IterEntries(ctx context.Context, req ListEntriesRequest) iter.Seq2[EntryRecord, error] {
	return c.client.iterEntriesWithConfig(ctx, c.cacheID, req, c.keyring)
}

// ListBundles returns one page of bundle summaries in this cache.
func (c *Cache) ListBundles(ctx context.Context, req ListBundlesRequest) (*Page[BundleSummaryRecord], error) {
	return c.client.ListBundles(ctx, c.cacheID, req)
}

// IterBundles returns an auto-paginating Go 1.24 iterator over bundle summaries in this cache.
func (c *Cache) IterBundles(ctx context.Context, req ListBundlesRequest) iter.Seq2[BundleSummaryRecord, error] {
	return c.client.IterBundles(ctx, c.cacheID, req)
}

// BundleVersions returns one page of version records for a bundle in this cache.
func (c *Cache) BundleVersions(ctx context.Context, req VersionsRequest) (*Page[BundleVersionRecord], error) {
	return c.client.BundleVersions(ctx, c.cacheID, req)
}

// IterBundleVersions returns an auto-paginating Go 1.24 iterator over version
// records for a bundle in this cache.
func (c *Cache) IterBundleVersions(ctx context.Context, req VersionsRequest) iter.Seq2[BundleVersionRecord, error] {
	return c.client.IterBundleVersions(ctx, c.cacheID, req)
}

// Bundle returns a scoped *Bundle handle bound to bundleID and an optional
// bundleVersion. When bundleVersion is omitted or empty, server-default
// versioning ("default") applies.
func (c *Cache) Bundle(bundleID string, bundleVersion ...string) *Bundle {
	var ver string
	if len(bundleVersion) > 0 {
		ver = bundleVersion[0]
	}
	return &Bundle{
		cache:         c,
		bundleID:      bundleID,
		bundleVersion: ver,
	}
}

// Bundle is a scoped handle bound to a cache, bundle ID, and optional bundle
// version. It is immutable and safe for concurrent use across goroutines.
type Bundle struct {
	cache         *Cache
	bundleID      string
	bundleVersion string
}

// Version returns a new *Bundle handle scoped to bundleVersion without
// modifying the receiver.
func (b *Bundle) Version(bundleVersion string) *Bundle {
	return &Bundle{
		cache:         b.cache,
		bundleID:      b.bundleID,
		bundleVersion: bundleVersion,
	}
}

// CacheID returns the parent cache ID.
func (b *Bundle) CacheID() string {
	return b.cache.cacheID
}

// ID returns the bound bundle ID.
func (b *Bundle) ID() string {
	return b.bundleID
}

// BundleVersion returns the bound bundle version, or empty string if default.
func (b *Bundle) BundleVersion() string {
	return b.bundleVersion
}

// String redacts parent client credentials and encryption keys when formatting a Bundle.
func (b Bundle) String() string {
	cacheID := ""
	if b.cache != nil {
		cacheID = b.cache.cacheID
	}
	return fmt.Sprintf("Bundle{cacheID:%q, bundleID:%q, bundleVersion:%q}", cacheID, b.bundleID, b.bundleVersion)
}

// GoString redacts parent client credentials and encryption keys for %#v formatting.
func (b Bundle) GoString() string {
	return b.String()
}

// LogValue redacts parent client credentials and encryption keys when logging a Bundle with log/slog.
func (b Bundle) LogValue() slog.Value {
	cacheID := ""
	if b.cache != nil {
		cacheID = b.cache.cacheID
	}
	return slog.GroupValue(
		slog.String("cache_id", cacheID),
		slog.String("bundle_id", b.bundleID),
		slog.String("bundle_version", b.bundleVersion),
	)
}

// Get looks up matching cached answers for question in this bundle.
func (b *Bundle) Get(ctx context.Context, question string, opts ...BundleGetOption) (*GetResponse, error) {
	req := GetRequest{
		BundleID:      b.bundleID,
		BundleVersion: b.bundleVersion,
		Question:      question,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&req)
		}
	}
	return b.cache.Get(ctx, req)
}

// Set stores an answer for question in this bundle.
func (b *Bundle) Set(ctx context.Context, question, answer string, opts ...BundleSetOption) (*SetResponse, error) {
	cfg := bundleSetConfig{
		req: SetRequest{
			BundleID:      b.bundleID,
			BundleVersion: b.bundleVersion,
			Question:      question,
			Answer:        answer,
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if cfg.err != nil {
		return nil, cfg.err
	}
	if cfg.ifRevisionSet && (cfg.req.IfRevision == nil || *cfg.req.IfRevision < 1) {
		return nil, invalidInputError(
			"if_revision must be >= 1",
			FieldError{Field: "if_revision", Message: "must be >= 1"},
		)
	}
	if cfg.expireInSecSet && cfg.req.ExpireInSeconds == 0 {
		return nil, invalidInputError(
			"expire_in_seconds must be > 0",
			FieldError{Field: "expire_in_seconds", Message: "must be > 0"},
		)
	}
	return b.cache.Set(ctx, cfg.req)
}

// GetOrSet performs a fail-open read-through lookup for question in this bundle.
func (b *Bundle) GetOrSet(
	ctx context.Context,
	question string,
	produce func(context.Context) (ProducedAnswer, error),
	opts ...GetOrSetOption,
) (GetOrSetOutcome, error) {
	req := GetOrSetRequest{
		BundleID:      b.bundleID,
		BundleVersion: b.bundleVersion,
		Question:      question,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&req)
		}
	}
	return b.cache.GetOrSet(ctx, req, produce)
}

// Delete deletes the cached entry for question in this bundle (and version if bound).
func (b *Bundle) Delete(ctx context.Context, question string) (*DeleteResponse, error) {
	return b.cache.Delete(ctx, DeleteRequest{
		BundleID:      b.bundleID,
		BundleVersion: b.bundleVersion,
		Question:      question,
	})
}

// DeleteAll deletes all versions and entries for this bundle ID.
func (b *Bundle) DeleteAll(ctx context.Context) (*DeleteBundleResponse, error) {
	return b.cache.DeleteBundle(ctx, b.bundleID)
}

// Diff compares answers for question between fromVersion and toVersion of this bundle.
func (b *Bundle) Diff(
	ctx context.Context,
	fromVersion, toVersion, question string,
	opts ...DiffOption,
) (*DiffResponse, error) {
	req := DiffRequest{
		BundleID:    b.bundleID,
		FromVersion: fromVersion,
		ToVersion:   toVersion,
		Question:    question,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&req)
		}
	}
	return b.cache.Diff(ctx, req)
}

func (b *Bundle) buildListEntriesRequest(opts []ListEntriesOption) ListEntriesRequest {
	req := ListEntriesRequest{
		BundleID: b.bundleID,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&req)
		}
	}
	if !req.AllVersions && b.bundleVersion != "" {
		req.BundleVersion = b.bundleVersion
	}
	return req
}

// ListEntries returns one page of active entries scoped to this bundle
// (and its bound version unless WithAllVersions(true) is set).
func (b *Bundle) ListEntries(ctx context.Context, opts ...ListEntriesOption) (*ListEntriesResponse, error) {
	return b.cache.ListEntries(ctx, b.buildListEntriesRequest(opts))
}

// IterEntries returns an auto-paginating Go 1.24 iterator over active entries
// scoped to this bundle (and its bound version unless WithAllVersions(true) is set).
func (b *Bundle) IterEntries(ctx context.Context, opts ...ListEntriesOption) iter.Seq2[EntryRecord, error] {
	return b.cache.IterEntries(ctx, b.buildListEntriesRequest(opts))
}

func (b *Bundle) buildVersionsRequest(opts []VersionsOption) VersionsRequest {
	req := VersionsRequest{
		BundleID: b.bundleID,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&req)
		}
	}
	return req
}

// Versions returns one page of recorded versions for this bundle.
func (b *Bundle) Versions(ctx context.Context, opts ...VersionsOption) (*Page[BundleVersionRecord], error) {
	return b.cache.BundleVersions(ctx, b.buildVersionsRequest(opts))
}

// IterVersions returns an auto-paginating Go 1.24 iterator over recorded
// versions for this bundle.
func (b *Bundle) IterVersions(ctx context.Context, opts ...VersionsOption) iter.Seq2[BundleVersionRecord, error] {
	return b.cache.IterBundleVersions(ctx, b.buildVersionsRequest(opts))
}
