package semcache

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type clientConfig struct {
	endpoint              string
	hasEndpoint           bool
	region                string
	hasRegion             bool
	apiKey                string
	keyring               *Keyring
	callTimeout           time.Duration
	getTimeout            time.Duration
	retry                 RetryPolicy
	followRegionRedirects bool
	httpClient            *http.Client
	hasHTTP               bool
	err                   error
}

// ClientOption configures a Client created with NewClient.
type ClientOption func(*clientConfig)

// WithEndpoint sets a custom Semcache API base URL (default https://api.semcache.io).
// Mutually exclusive with WithRegion.
func WithEndpoint(endpoint string) ClientOption {
	return func(cfg *clientConfig) {
		cfg.endpoint = endpoint
		cfg.hasEndpoint = true
	}
}

// WithRegion routes requests to a single-region endpoint
// (https://{region}.api.semcache.io), e.g. "eu-central-1".
// Mutually exclusive with WithEndpoint.
func WithRegion(region string) ClientOption {
	return func(cfg *clientConfig) {
		cfg.region = region
		cfg.hasRegion = true
	}
}

// WithAPIKey sets the bearer API key sent in the Authorization header.
func WithAPIKey(apiKey string) ClientOption {
	return func(cfg *clientConfig) {
		cfg.apiKey = apiKey
	}
}

// WithKeyring configures client-side AES-256-GCM encryption and decryption for
// all cache operations performed through the client unless overridden by a
// scoped *Cache handle.
func WithKeyring(keyring *Keyring) ClientOption {
	return func(cfg *clientConfig) {
		cfg.keyring = keyring
	}
}

// WithCallTimeout sets the default per-call deadline budget (default 10s).
func WithCallTimeout(d time.Duration) ClientOption {
	return func(cfg *clientConfig) {
		cfg.callTimeout = d
	}
}

// WithGetTimeout sets the fast lookup deadline budget used by GetOrSet
// (default 1500ms).
func WithGetTimeout(d time.Duration) ClientOption {
	return func(cfg *clientConfig) {
		cfg.getTimeout = d
	}
}

// WithRetryPolicy sets the bounded retry configuration for retryable requests.
func WithRetryPolicy(policy RetryPolicy) ClientOption {
	return func(cfg *clientConfig) {
		cfg.retry = policy
	}
}

// WithFollowRegionRedirects opts into automatically following verified HTTP 421
// (wrong_region) responses (at most once per call) and caching the resolved
// regional endpoint per cache ID on this Client. Defaults to false so misrouted
// single-region clients fail loudly unless opted in.
func WithFollowRegionRedirects(follow bool) ClientOption {
	return func(cfg *clientConfig) {
		cfg.followRegionRedirects = follow
	}
}

// WithHTTPClient sets the underlying HTTP client transport.
// The provided client is shallow-copied and its CheckRedirect is configured to
// reject redirects (http.ErrUseLastResponse) so bearer tokens are never leaked.
func WithHTTPClient(hc *http.Client) ClientOption {
	return func(cfg *clientConfig) {
		cfg.httpClient = hc
		cfg.hasHTTP = true
	}
}

func validateEndpoint(raw string) (string, error) {
	trimmed := strings.TrimRight(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", fmt.Errorf("semcache: invalid endpoint %q: must not be empty", raw)
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("semcache: invalid endpoint %q: %w", raw, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return "", fmt.Errorf("semcache: invalid endpoint %q: expected http:// or https://", raw)
	}
	if parsed.Host == "" {
		return "", fmt.Errorf("semcache: invalid endpoint %q: missing host", raw)
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("semcache: invalid endpoint %q: must not include query or fragment", raw)
	}
	return trimmed, nil
}

func isValidRegionSlug(region string) bool {
	if len(region) < 2 || len(region) > 32 {
		return false
	}
	if strings.Contains(region, "--") {
		return false
	}
	first := region[0]
	if first < 'a' || first > 'z' {
		return false
	}
	last := region[len(region)-1]
	if !((last >= 'a' && last <= 'z') || (last >= '0' && last <= '9')) {
		return false
	}
	for i := 1; i < len(region)-1; i++ {
		c := region[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
			return false
		}
	}
	return true
}

func isLoopbackHost(host string) bool {
	lower := strings.ToLower(host)
	if lower == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func trustedRegionApex(host string) string {
	lower := strings.ToLower(host)
	for _, apex := range []string{"api.semcache.io", "api.staging.semcache.io"} {
		if lower == apex {
			return apex
		}
		suffix := "." + apex
		if strings.HasSuffix(lower, suffix) {
			prefix := strings.TrimSuffix(lower, suffix)
			if isValidRegionSlug(prefix) {
				return apex
			}
		}
	}
	return ""
}

func resolveTrustedRedirectEndpoint(candidate, configuredBaseURL string) (string, bool) {
	target, err := url.Parse(strings.TrimSpace(candidate))
	if err != nil {
		return "", false
	}
	configured, err := url.Parse(strings.TrimSpace(configuredBaseURL))
	if err != nil {
		return "", false
	}
	if target.Scheme == "" || target.Host == "" || configured.Host == "" {
		return "", false
	}
	if target.User != nil || target.RawQuery != "" || target.Fragment != "" {
		return "", false
	}
	if target.Path != "" && target.Path != "/" {
		return "", false
	}
	if isLoopbackHost(configured.Hostname()) {
		if target.Scheme != configured.Scheme || !isLoopbackHost(target.Hostname()) {
			return "", false
		}
		return target.Scheme + "://" + target.Host, true
	}
	if target.Scheme != "https" || target.Port() != "" {
		return "", false
	}
	configuredApex := trustedRegionApex(configured.Hostname())
	targetApex := trustedRegionApex(target.Hostname())
	if configuredApex == "" || configuredApex != targetApex {
		return "", false
	}
	return "https://" + strings.ToLower(target.Hostname()), true
}

func regionalEndpoint(region string) (string, error) {
	if !isValidRegionSlug(region) {
		return "", fmt.Errorf("semcache: invalid region %q: expected lowercase region slug like %q", region, "eu-central-1")
	}
	return "https://" + region + ".api.semcache.io", nil
}

func resolveEndpoint(cfg *clientConfig) (string, error) {
	if cfg.hasEndpoint && cfg.hasRegion {
		return "", errors.New("semcache: specify either WithEndpoint or WithRegion, not both")
	}
	if cfg.hasEndpoint {
		return validateEndpoint(cfg.endpoint)
	}
	if cfg.hasRegion {
		return regionalEndpoint(cfg.region)
	}
	return DefaultEndpoint, nil
}

func validateRetryPolicy(p RetryPolicy) error {
	if p.MaxAttempts < 1 {
		return fmt.Errorf("semcache: retry MaxAttempts must be >= 1 (got %d)", p.MaxAttempts)
	}
	if p.InitialBackoff < 0 {
		return fmt.Errorf("semcache: retry InitialBackoff must be >= 0 (got %s)", p.InitialBackoff)
	}
	if p.MaxBackoff < p.InitialBackoff {
		return fmt.Errorf("semcache: retry MaxBackoff (%s) must be >= InitialBackoff (%s)", p.MaxBackoff, p.InitialBackoff)
	}
	return nil
}

func cloneHTTPClientNoRedirect(hc *http.Client) *http.Client {
	var cloned http.Client
	if hc != nil {
		cloned = *hc
	}
	cloned.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &cloned
}

type cacheConfig struct {
	keyring                *Keyring
	hasKeyring             bool
	defaultExpireInSeconds uint64
	err                    error
}

// CacheOption configures a scoped *Cache handle created with Client.Cache.
type CacheOption func(*cacheConfig)

// WithCacheKeyring overrides the client keyring for a specific *Cache handle.
// Passing nil disables client-side encryption for that cache handle even when
// the parent Client has a default keyring.
func WithCacheKeyring(keyring *Keyring) CacheOption {
	return func(cfg *cacheConfig) {
		cfg.keyring = keyring
		cfg.hasKeyring = true
	}
}

// WithDefaultTTL configures the default expiration duration applied to Set and
// GetOrSet writes on the scoped *Cache handle (and its *Bundle handles) when
// neither ExpireInSeconds nor ExpireAt is provided on the call.
// The duration must be at least 1 second and a whole number of seconds.
func WithDefaultTTL(d time.Duration) CacheOption {
	return func(cfg *cacheConfig) {
		if d < time.Second {
			cfg.err = fmt.Errorf("semcache: default TTL must be at least 1 second (got %s)", d)
			return
		}
		if d%time.Second != 0 {
			cfg.err = fmt.Errorf("semcache: default TTL must be a whole number of seconds (got %s)", d)
			return
		}
		cfg.defaultExpireInSeconds = uint64(d / time.Second)
	}
}

// WithDefaultExpireInSeconds configures the default TTL in seconds (> 0) for
// Set and GetOrSet writes on the scoped *Cache handle (and its *Bundle handles).
func WithDefaultExpireInSeconds(seconds uint64) CacheOption {
	return func(cfg *cacheConfig) {
		if seconds == 0 {
			cfg.err = errors.New("semcache: default expire_in_seconds must be > 0")
			return
		}
		cfg.defaultExpireInSeconds = seconds
	}
}

// BundleGetOption configures Bundle.Get.
type BundleGetOption func(*GetRequest)

// WithGetK sets the maximum number of candidates to return.
func WithGetK(k int) BundleGetOption {
	return func(req *GetRequest) {
		req.K = k
	}
}

// WithGetConsistent requests a strongly consistent read.
func WithGetConsistent(consistent bool) BundleGetOption {
	return func(req *GetRequest) {
		req.Consistent = consistent
	}
}

// WithBypassGoldenLock explicitly bypasses an active Golden Lock to inspect
// the requested bundle version (requires golden_lock:bypass scope).
func WithBypassGoldenLock(bypass bool) BundleGetOption {
	return func(req *GetRequest) {
		req.BypassGoldenLock = bypass
	}
}

type bundleSetConfig struct {
	req               SetRequest
	ifRevisionSet     bool
	expireInSecSet    bool
	expireInSecValues int
	err               error
}

// BundleSetOption configures Bundle.Set.
type BundleSetOption func(*bundleSetConfig)

// WithOnlyIfNew stores the entry only if no active entry exists for the key.
func WithOnlyIfNew() BundleSetOption {
	return func(cfg *bundleSetConfig) {
		cfg.req.OnlyIfNew = true
	}
}

// WithIfMatch stores the entry only if the current entry's ETag matches etag.
func WithIfMatch(etag string) BundleSetOption {
	return func(cfg *bundleSetConfig) {
		if strings.TrimSpace(etag) == "" {
			cfg.err = invalidInputError(
				"if_match must not be empty",
				FieldError{Field: "if_match", Message: "must not be empty"},
			)
			return
		}
		cfg.req.IfMatch = etag
	}
}

// WithIfRevision stores the entry only if the current entry's revision equals
// revision (>= 1).
func WithIfRevision(revision uint64) BundleSetOption {
	return func(cfg *bundleSetConfig) {
		cfg.ifRevisionSet = true
		cfg.req.IfRevision = Ptr(revision)
	}
}

// WithExpireInSeconds sets a relative TTL in seconds (> 0).
// Mutually exclusive with WithExpireAt.
func WithExpireInSeconds(seconds uint64) BundleSetOption {
	return func(cfg *bundleSetConfig) {
		cfg.expireInSecSet = true
		cfg.expireInSecValues++
		cfg.req.ExpireInSeconds = seconds
	}
}

// WithTTL sets a relative TTL duration (must be a positive whole number of
// seconds). Mutually exclusive with WithExpireAt.
func WithTTL(d time.Duration) BundleSetOption {
	return func(cfg *bundleSetConfig) {
		cfg.expireInSecSet = true
		cfg.expireInSecValues++
		if d < time.Second {
			cfg.err = invalidInputError(
				fmt.Sprintf("expire_in_seconds TTL must be at least 1 second (got %s)", d),
				FieldError{Field: "expire_in_seconds", Message: "must be at least 1 second"},
			)
			return
		}
		if d%time.Second != 0 {
			cfg.err = invalidInputError(
				fmt.Sprintf("expire_in_seconds TTL must be a whole number of seconds (got %s)", d),
				FieldError{Field: "expire_in_seconds", Message: "must be a whole number of seconds"},
			)
			return
		}
		cfg.req.ExpireInSeconds = uint64(d / time.Second)
	}
}

// WithExpireAt sets an absolute expiration timestamp.
// Mutually exclusive with WithExpireInSeconds and WithTTL.
func WithExpireAt(t time.Time) BundleSetOption {
	return func(cfg *bundleSetConfig) {
		ts := t
		cfg.req.ExpireAt = &ts
	}
}

// WithProvenance attaches caller-supplied provenance metadata to the stored entry.
func WithProvenance(provenance *EntryProvenance) BundleSetOption {
	return func(cfg *bundleSetConfig) {
		cfg.req.Provenance = provenance
	}
}

// WithDocuments attaches a document manifest upserted for the bundle version.
func WithDocuments(documents []DocumentManifestEntry) BundleSetOption {
	return func(cfg *bundleSetConfig) {
		cfg.req.Documents = documents
	}
}

// GetOrSetOption configures Bundle.GetOrSet.
type GetOrSetOption func(*GetOrSetRequest)

// WithGetOrSetConsistent requests a strongly consistent lookup.
func WithGetOrSetConsistent(consistent bool) GetOrSetOption {
	return func(req *GetOrSetRequest) {
		req.Consistent = consistent
	}
}

// WithGetOrSetBypassGoldenLock explicitly bypasses an active Golden Lock on lookup.
func WithGetOrSetBypassGoldenLock(bypass bool) GetOrSetOption {
	return func(req *GetOrSetRequest) {
		req.BypassGoldenLock = bypass
	}
}

// WithGetOrSetDocuments attaches a document manifest upserted when storing on a miss.
func WithGetOrSetDocuments(documents []DocumentManifestEntry) GetOrSetOption {
	return func(req *GetOrSetRequest) {
		req.Documents = documents
	}
}

// DiffOption configures Bundle.Diff.
type DiffOption func(*DiffRequest)

// WithDiffConsistent requests a strongly consistent diff lookup.
func WithDiffConsistent(consistent bool) DiffOption {
	return func(req *DiffRequest) {
		req.Consistent = consistent
	}
}

// ListEntriesOption configures Bundle.ListEntries and Bundle.IterEntries.
type ListEntriesOption func(*ListEntriesRequest)

// WithEntriesMatch filters entries with a case-insensitive wildcard pattern
// ('*', '?') matched against question.
func WithEntriesMatch(pattern string) ListEntriesOption {
	return func(req *ListEntriesRequest) {
		req.Match = pattern
	}
}

// WithIncludeAnswers opts into returning stored answers alongside metadata.
func WithIncludeAnswers(include bool) ListEntriesOption {
	return func(req *ListEntriesRequest) {
		req.IncludeAnswers = include
	}
}

// WithAllVersions includes older bundle versions instead of only the latest or
// scoped version.
func WithAllVersions(all bool) ListEntriesOption {
	return func(req *ListEntriesRequest) {
		req.AllVersions = all
	}
}

// WithEntriesLimit sets the maximum number of entries returned per page.
func WithEntriesLimit(limit int) ListEntriesOption {
	return func(req *ListEntriesRequest) {
		req.Limit = limit
	}
}

// WithEntriesCursor resumes listing from an opaque pagination cursor.
func WithEntriesCursor(cursor string) ListEntriesOption {
	return func(req *ListEntriesRequest) {
		req.Cursor = cursor
	}
}

// WithEntriesConsistent requests a strongly consistent listing.
func WithEntriesConsistent(consistent bool) ListEntriesOption {
	return func(req *ListEntriesRequest) {
		req.Consistent = consistent
	}
}

// VersionsOption configures Bundle.Versions and Bundle.IterVersions.
type VersionsOption func(*VersionsRequest)

// WithVersionsLimit sets the maximum number of versions returned per page.
func WithVersionsLimit(limit int) VersionsOption {
	return func(req *VersionsRequest) {
		req.Limit = limit
	}
}

// WithVersionsCursor resumes version listing from an opaque pagination cursor.
func WithVersionsCursor(cursor string) VersionsOption {
	return func(req *VersionsRequest) {
		req.Cursor = cursor
	}
}

// WithVersionsConsistent requests a strongly consistent version listing.
func WithVersionsConsistent(consistent bool) VersionsOption {
	return func(req *VersionsRequest) {
		req.Consistent = consistent
	}
}
