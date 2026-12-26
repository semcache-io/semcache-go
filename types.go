package semcache

import (
	"strings"
	"time"
	"unicode"
)

const (
	// DefaultEndpoint is the default global Semcache API base URL.
	DefaultEndpoint = "https://api.semcache.io"

	// DefaultBundleVersion is the canonical bundle version applied by the server
	// when BundleVersion is omitted on Get, Set, or Delete.
	DefaultBundleVersion = "default"

	// MaxQuestionChars is the maximum Unicode code-point (rune) length accepted
	// for a question by Semcache.
	MaxQuestionChars = 4096

	// Version is the semantic version of this SDK.
	Version = "0.3.0"
)

// SanitizeQuestion removes invisible Unicode control characters (category Cc)
// while keeping '\n', '\r', and '\t', matching server-side normalization so
// client encryption AAD and wire payloads stay aligned.
func SanitizeQuestion(raw string) string {
	needsClean := false
	for _, r := range raw {
		if unicode.IsControl(r) && r != '\n' && r != '\r' && r != '\t' {
			needsClean = true
			break
		}
	}
	if !needsClean {
		return raw
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if !unicode.IsControl(r) || r == '\n' || r == '\r' || r == '\t' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Default timing and retry constants.
const (
	DefaultCallTimeout    = 10 * time.Second
	DefaultGetTimeout     = 1500 * time.Millisecond
	DefaultMaxAttempts    = 3
	DefaultInitialBackoff = 100 * time.Millisecond
	DefaultMaxBackoff     = 1 * time.Second
	defaultDeleteWorkers  = 8
)

// Ptr returns a pointer to v. Useful for optional pointer fields such as
// SetRequest.ExpireAt or ProducedAnswer.ExpireAt.
func Ptr[T any](v T) *T {
	return &v
}

// RetryPolicy configures bounded retries for retryable requests.
type RetryPolicy struct {
	// MaxAttempts is the total number of attempts including the initial call (>= 1).
	MaxAttempts int
	// InitialBackoff is the base full-jitter delay before the first retry (>= 0).
	InitialBackoff time.Duration
	// MaxBackoff caps the exponential backoff delay (>= InitialBackoff).
	MaxBackoff time.Duration
}

// MatchedBy describes how a returned candidate matched the query question.
type MatchedBy string

const (
	MatchedByExactText MatchedBy = "exact_text"
	MatchedByMeaning   MatchedBy = "meaning"
)

// NoCandidatesReason explains why a lookup returned an empty candidate list.
type NoCandidatesReason string

const (
	NoCandidatesNoEntries NoCandidatesReason = "no_entries"
	NoCandidatesNoMatch   NoCandidatesReason = "no_match"
	// NoCandidatesUnavailable reports that semantic matching was temporarily unavailable.
	NoCandidatesUnavailable NoCandidatesReason = "unavailable"
)

// RegionInfo describes a single customer-facing deployment region returned by
// GET /v1/regions.
type RegionInfo struct {
	ID               string `json:"id"`
	Label            string `json:"label"`
	ShortLabel       string `json:"short_label"`
	Endpoint         string `json:"endpoint"`
	AcceptsNewCaches bool   `json:"accepts_new_caches"`
}

// RegionsResponse is returned by Client.ListRegions.
type RegionsResponse struct {
	GlobalEndpoint string       `json:"global_endpoint"`
	Regions        []RegionInfo `json:"regions"`
}

// Candidate is a single matched entry returned by Get or Diff.
type Candidate struct {
	Question    string    `json:"question"`
	Answer      string    `json:"answer"`
	ETag        string    `json:"etag"`
	Revision    uint64    `json:"revision"`
	Probability float64   `json:"probability"`
	MatchedBy   MatchedBy `json:"matched_by"`
}

// GetRequest is the input for POST /v1/caches/{cache_id}/get.
type GetRequest struct {
	BundleID      string `json:"bundle_id"`
	BundleVersion string `json:"bundle_version,omitempty"`
	Question      string `json:"question"`
	K             int    `json:"k,omitempty"`
	Consistent    bool   `json:"consistent,omitempty"`
}

// GetResponse is returned by Client.Get.
type GetResponse struct {
	CacheID    string             `json:"cache_id"`
	Encrypted  bool               `json:"encrypted"`
	Candidates []Candidate        `json:"candidates"`
	Reason     NoCandidatesReason `json:"reason,omitempty"`
}

// SetRequest is the input for POST /v1/caches/{cache_id}/set.
//
// ExpireInSeconds and ExpireAt are mutually exclusive.
// OnlyIfNew, IfMatch, and IfRevision are mutually exclusive conditional-write
// preconditions; conditional writes are never retried automatically.
type SetRequest struct {
	BundleID        string
	BundleVersion   string
	Question        string
	Answer          string
	OnlyIfNew       bool
	IfMatch         string
	IfRevision      *uint64
	ExpireInSeconds uint64
	ExpireAt        *time.Time
}

// SetResponse is returned by Client.Set.
type SetResponse struct {
	CacheID  string `json:"cache_id"`
	Stored   bool   `json:"stored"`
	ETag     string `json:"etag,omitempty"`
	Revision uint64 `json:"revision,omitempty"`
}

// DeleteRequest is the input for POST /v1/caches/{cache_id}/delete.
type DeleteRequest struct {
	BundleID      string `json:"bundle_id"`
	BundleVersion string `json:"bundle_version,omitempty"`
	Question      string `json:"question"`
}

// DeleteResponse is returned by Client.Delete.
type DeleteResponse struct {
	CacheID string `json:"cache_id"`
	Deleted bool   `json:"deleted"`
}

// DeleteBundleResponse is returned by Client.DeleteBundle.
type DeleteBundleResponse struct {
	CacheID string `json:"cache_id"`
	Deleted bool   `json:"deleted"`
}

// DeleteBundlesResult holds the per-bundle outcome from Client.DeleteBundles.
type DeleteBundlesResult struct {
	BundleID string
	Deleted  bool
	Err      error
}

// DiffRequest is the input for POST /v1/caches/{cache_id}/diff.
type DiffRequest struct {
	BundleID    string `json:"bundle_id"`
	FromVersion string `json:"from_version"`
	ToVersion   string `json:"to_version"`
	Question    string `json:"question"`
}

// DiffSide holds the match result for one side (From or To) of a DiffResponse.
type DiffSide struct {
	BundleVersion string             `json:"bundle_version"`
	Candidate     *Candidate         `json:"candidate,omitempty"`
	AnswerDigest  string             `json:"answer_digest,omitempty"`
	Reason        NoCandidatesReason `json:"reason,omitempty"`
}

// DiffResponse is returned by Client.Diff.
type DiffResponse struct {
	CacheID       string   `json:"cache_id"`
	Encrypted     bool     `json:"encrypted"`
	Question      string   `json:"question"`
	From          DiffSide `json:"from"`
	To            DiffSide `json:"to"`
	AnswerChanged *bool    `json:"answer_changed,omitempty"`
}

// ListEntriesRequest is the input for POST /v1/caches/{cache_id}/entries.
type ListEntriesRequest struct {
	BundleID       string `json:"bundle_id,omitempty"`
	BundleVersion  string `json:"bundle_version,omitempty"`
	Match          string `json:"match,omitempty"`
	IncludeAnswers bool   `json:"include_answers,omitempty"`
	AllVersions    bool   `json:"all_versions,omitempty"`
	Limit          int    `json:"limit,omitempty"`
	Cursor         string `json:"cursor,omitempty"`
	Consistent     bool   `json:"consistent,omitempty"`
}

// EntryRecord describes a single cached entry returned by ListEntries.
type EntryRecord struct {
	ID            string  `json:"id"`
	BundleID      string  `json:"bundle_id"`
	BundleVersion string  `json:"bundle_version"`
	Question      string  `json:"question"`
	Answer        *string `json:"answer,omitempty"`
	AnswerBytes   int     `json:"answer_bytes"`
	ETag          string  `json:"etag"`
	Revision      uint64  `json:"revision"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
	ExpiresAt     string  `json:"expires_at,omitempty"`
}

// ListEntriesResponse is returned by Client.ListEntries.
type ListEntriesResponse struct {
	CacheID    string        `json:"cache_id"`
	Encrypted  bool          `json:"encrypted"`
	Items      []EntryRecord `json:"items"`
	NextCursor string        `json:"next_cursor,omitempty"`
}

// ListBundlesRequest is the input for POST /v1/caches/{cache_id}/bundles.
type ListBundlesRequest struct {
	Match      string `json:"match,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
	Consistent bool   `json:"consistent,omitempty"`
}

// BundleSummaryRecord summarizes one live bundle in a cache.
type BundleSummaryRecord struct {
	BundleID     string `json:"bundle_id"`
	CreatedAt    string `json:"created_at"`
	VersionCount int64  `json:"version_count"`
	EntryCount   int64  `json:"entry_count"`
}

// VersionsRequest is the input for POST /v1/caches/{cache_id}/versions.
type VersionsRequest struct {
	BundleID string `json:"bundle_id"`
	Limit    int    `json:"limit,omitempty"`
	Cursor   string `json:"cursor,omitempty"`
}

// BundleVersionRecord describes one recorded version of a bundle.
type BundleVersionRecord struct {
	BundleVersion   string `json:"bundle_version"`
	PreviousVersion string `json:"previous_version,omitempty"`
	FirstSeenAt     string `json:"first_seen_at"`
}

// Page is a cursor-paginated response list.
type Page[T any] struct {
	Items      []T    `json:"items"`
	NextCursor string `json:"next_cursor,omitempty"`
}

// ProducedAnswer is returned by the producer callback passed to GetOrSet.
//
// Zero values are cacheable by default (Uncacheable == false).
// ExpireInSeconds and ExpireAt are mutually exclusive; when neither is set,
// a scoped *Cache handle's default TTL applies if configured.
type ProducedAnswer struct {
	Answer          string
	Uncacheable     bool
	ExpireInSeconds uint64
	ExpireAt        *time.Time
}

// GetOrSetRequest configures a fail-open read-through lookup.
type GetOrSetRequest struct {
	BundleID      string
	BundleVersion string
	Question      string
	Consistent    bool
}

// GetOrSetOutcome describes the result of a GetOrSet call.
type GetOrSetOutcome struct {
	Hit             bool
	Degraded        bool
	Stored          bool
	Answer          string
	MatchedQuestion string
	ETag            string
	Revision        uint64
	Probability     float64
	MatchedBy       MatchedBy
	DegradeErr      error
	StoreErr        error
}

// BundlePart represents one named document or payload included in a
// deterministic BundleVersion fingerprint.
type BundlePart struct {
	Name    string
	Content []byte
}
