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

// TrustStatus describes the governance verification state of a stored answer.
type TrustStatus string

const (
	TrustStatusAutoCached    TrustStatus = "auto_cached"
	TrustStatusHumanVerified TrustStatus = "human_verified"
	TrustStatusHumanEdited   TrustStatus = "human_edited"
)

// ActorKind classifies the authenticated actor performing a request or mutation.
type ActorKind string

const (
	ActorKindAPIKey ActorKind = "api_key"
	ActorKindUser   ActorKind = "user"
	ActorKindSystem ActorKind = "system"
)

// Actor is the wire representation of an audit or event actor.
type Actor struct {
	Kind  ActorKind `json:"kind"`
	ID    string    `json:"id,omitempty"`
	Label string    `json:"label,omitempty"`
}

// SourceCitation is a citation pointer attached to an answer's provenance metadata.
type SourceCitation struct {
	Doc     string `json:"doc"`
	Section string `json:"section,omitempty"`
	Page    string `json:"page,omitempty"`
}

// EntryProvenance describes how a cached answer was produced.
type EntryProvenance struct {
	Agent         string           `json:"agent,omitempty"`
	Model         string           `json:"model,omitempty"`
	PromptVersion string           `json:"prompt_version,omitempty"`
	Citations     []SourceCitation `json:"citations,omitempty"`
	TraceID       string           `json:"trace_id,omitempty"`
	Custom        any              `json:"custom,omitempty"`
}

// DocumentManifestEntry is a metadata-only descriptor for one source document
// inside a bundle version (zero raw file contents).
type DocumentManifestEntry struct {
	DocID       string `json:"doc_id,omitempty"`
	Title       string `json:"title,omitempty"`
	Filename    string `json:"filename"`
	Description string `json:"description,omitempty"`
	Hash        string `json:"hash"`
	SizeBytes   uint64 `json:"size_bytes"`
	MimeType    string `json:"mime_type,omitempty"`
	SourceURL   string `json:"source_url,omitempty"`
	CreatedAt   string `json:"created_at,omitempty"`
	UpdatedAt   string `json:"updated_at,omitempty"`
}

// DocumentDiffStatus classifies a source document change between two bundle versions.
type DocumentDiffStatus string

const (
	DocumentDiffStatusUnchanged DocumentDiffStatus = "unchanged"
	DocumentDiffStatusModified  DocumentDiffStatus = "modified"
	DocumentDiffStatusAdded     DocumentDiffStatus = "added"
	DocumentDiffStatusRemoved   DocumentDiffStatus = "removed"
)

// DocumentDiffItem describes one changed, added, removed, or unchanged source
// document between two bundle version manifests.
type DocumentDiffItem struct {
	DocKey string                 `json:"doc_key"`
	Status DocumentDiffStatus     `json:"status"`
	From   *DocumentManifestEntry `json:"from,omitempty"`
	To     *DocumentManifestEntry `json:"to,omitempty"`
}

// GoldenLockMeta is active Golden Lock metadata attached to Get responses when
// a bundle is locked.
type GoldenLockMeta struct {
	GoldenVersion string `json:"golden_version"`
	Bypassed      bool   `json:"bypassed"`
}

// StageCandidateHint is a background staging hint returned by Get when a
// Golden-Locked bundle receives traffic for an unfrozen newer version that
// does not yet have the matched canonical question populated.
type StageCandidateHint struct {
	BundleVersion     string `json:"bundle_version"`
	CanonicalQuestion string `json:"canonical_question"`
	Needed            bool   `json:"needed"`
}

// GoldenLockAction describes a recorded Golden Lock lifecycle transition.
type GoldenLockAction string

const (
	GoldenLockActionLocked     GoldenLockAction = "locked"
	GoldenLockActionFrozen     GoldenLockAction = "frozen"
	GoldenLockActionUnfrozen   GoldenLockAction = "unfrozen"
	GoldenLockActionApproved   GoldenLockAction = "approved"
	GoldenLockActionRolledBack GoldenLockAction = "rolled_back"
	GoldenLockActionUnlocked   GoldenLockAction = "unlocked"
)

// GoldenReviewStatus classifies an entry comparison inside a Golden Lock Change Review.
type GoldenReviewStatus string

const (
	GoldenReviewStatusUnchanged          GoldenReviewStatus = "unchanged"
	GoldenReviewStatusChanged            GoldenReviewStatus = "changed"
	GoldenReviewStatusMissingInCandidate GoldenReviewStatus = "missing_in_candidate"
	GoldenReviewStatusAddedInCandidate   GoldenReviewStatus = "added_in_candidate"
)

// TextDiffOp describes a single operation in a structured text diff segment.
type TextDiffOp string

const (
	TextDiffOpEqual  TextDiffOp = "equal"
	TextDiffOpInsert TextDiffOp = "insert"
	TextDiffOpDelete TextDiffOp = "delete"
)

// TextDiffGranularity describes the granularity chosen for a structured text diff.
type TextDiffGranularity string

const (
	TextDiffGranularityWord        TextDiffGranularity = "word"
	TextDiffGranularityLine        TextDiffGranularity = "line"
	TextDiffGranularitySummaryOnly TextDiffGranularity = "summary_only"
)

// TextDiffSegment is one coalesced span inside a TextDiffPayload.
type TextDiffSegment struct {
	Op   TextDiffOp `json:"op"`
	Text string     `json:"text"`
}

// TextDiffPayload is a structured word- or line-level diff returned in Change Review.
type TextDiffPayload struct {
	Changed       bool                `json:"changed"`
	Granularity   TextDiffGranularity `json:"granularity"`
	Segments      []TextDiffSegment   `json:"segments"`
	InsertedChars int                 `json:"inserted_chars"`
	DeletedChars  int                 `json:"deleted_chars"`
}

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
	Question    string           `json:"question"`
	Answer      string           `json:"answer"`
	ETag        string           `json:"etag"`
	Revision    uint64           `json:"revision"`
	Probability float64          `json:"probability"`
	MatchedBy   MatchedBy        `json:"matched_by"`
	TrustStatus TrustStatus      `json:"trust_status,omitempty"`
	Provenance  *EntryProvenance `json:"provenance,omitempty"`
}

// GetRequest is the input for POST /v1/caches/{cache_id}/get.
type GetRequest struct {
	BundleID         string `json:"bundle_id"`
	BundleVersion    string `json:"bundle_version,omitempty"`
	Question         string `json:"question"`
	K                int    `json:"k,omitempty"`
	Consistent       bool   `json:"consistent,omitempty"`
	BypassGoldenLock bool   `json:"bypass_golden_lock,omitempty"`
}

// GetResponse is returned by Client.Get.
type GetResponse struct {
	CacheID             string              `json:"cache_id"`
	Encrypted           bool                `json:"encrypted"`
	ServedBundleVersion string              `json:"served_bundle_version,omitempty"`
	ServedBundleID      string              `json:"served_bundle_id,omitempty"`
	GoldenLock          *GoldenLockMeta     `json:"golden_lock,omitempty"`
	StageCandidate      *StageCandidateHint `json:"stage_candidate,omitempty"`
	Candidates          []Candidate         `json:"candidates"`
	Reason              NoCandidatesReason  `json:"reason,omitempty"`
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
	Provenance      *EntryProvenance
	Documents       []DocumentManifestEntry
}

// SetResponse is returned by Client.Set.
type SetResponse struct {
	CacheID       string `json:"cache_id"`
	Stored        bool   `json:"stored"`
	ETag          string `json:"etag,omitempty"`
	Revision      uint64 `json:"revision,omitempty"`
	BundleVersion string `json:"bundle_version,omitempty"`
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

// DeleteVersionRequest is the input for POST /v1/caches/{cache_id}/delete-version.
type DeleteVersionRequest struct {
	BundleID      string `json:"bundle_id"`
	BundleVersion string `json:"bundle_version"`
}

// DeleteVersionResponse is returned by Client.DeleteVersion.
type DeleteVersionResponse struct {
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
	Consistent  bool   `json:"consistent,omitempty"`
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
	ID                 string           `json:"id"`
	BundleID           string           `json:"bundle_id"`
	BundleVersion      string           `json:"bundle_version"`
	Question           string           `json:"question"`
	Answer             *string          `json:"answer,omitempty"`
	AnswerBytes        int              `json:"answer_bytes"`
	ETag               string           `json:"etag"`
	Revision           uint64           `json:"revision"`
	TrustStatus        TrustStatus      `json:"trust_status,omitempty"`
	VerifiedBy         *Actor           `json:"verified_by,omitempty"`
	VerifiedAt         string           `json:"verified_at,omitempty"`
	VerificationReason string           `json:"verification_reason,omitempty"`
	Provenance         *EntryProvenance `json:"provenance,omitempty"`
	Hits30d            *uint64          `json:"hits_30d,omitempty"`
	PendingV2Update    *bool            `json:"pending_v2_update,omitempty"`
	CreatedAt          string           `json:"created_at"`
	UpdatedAt          string           `json:"updated_at"`
	ExpiresAt          string           `json:"expires_at,omitempty"`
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
	BundleID            string                  `json:"bundle_id"`
	CreatedAt           string                  `json:"created_at"`
	VersionCount        int64                   `json:"version_count"`
	EntryCount          int64                   `json:"entry_count"`
	Title               string                  `json:"title,omitempty"`
	Description         string                  `json:"description,omitempty"`
	Tags                []string                `json:"tags,omitempty"`
	OwnerTeam           string                  `json:"owner_team,omitempty"`
	GoldenVersion       string                  `json:"golden_version,omitempty"`
	PendingVersionCount uint64                  `json:"pending_version_count,omitempty"`
	VerifiedEntryCount  uint64                  `json:"verified_entry_count,omitempty"`
	Documents           []DocumentManifestEntry `json:"documents,omitempty"`
	MetadataRevision    string                  `json:"metadata_revision,omitempty"`
}

// VersionsRequest is the input for POST /v1/caches/{cache_id}/versions.
type VersionsRequest struct {
	BundleID   string `json:"bundle_id"`
	Limit      int    `json:"limit,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
	Consistent bool   `json:"consistent,omitempty"`
}

// BundleVersionRecord describes one recorded version of a bundle.
type BundleVersionRecord struct {
	BundleVersion   string                  `json:"bundle_version"`
	PreviousVersion string                  `json:"previous_version,omitempty"`
	FirstSeenAt     string                  `json:"first_seen_at"`
	IsGolden        bool                    `json:"is_golden,omitempty"`
	FrozenForReview bool                    `json:"frozen_for_review,omitempty"`
	EntryCount      uint64                  `json:"entry_count,omitempty"`
	VersionHash     string                  `json:"version_hash,omitempty"`
	VersionLabel    string                  `json:"version_label,omitempty"`
	ChangeNote      string                  `json:"change_note,omitempty"`
	Documents       []DocumentManifestEntry `json:"documents,omitempty"`
}

// UpsertBundleMetadataRequest is the input for POST /v1/caches/{cache_id}/bundles/metadata.
type UpsertBundleMetadataRequest struct {
	BundleID          string                  `json:"bundle_id"`
	BundleVersion     string                  `json:"bundle_version,omitempty"`
	Title             string                  `json:"title,omitempty"`
	Description       string                  `json:"description,omitempty"`
	Tags              []string                `json:"tags,omitempty"`
	OwnerTeam         string                  `json:"owner_team,omitempty"`
	VersionLabel      string                  `json:"version_label,omitempty"`
	ClearVersionLabel bool                    `json:"-"`
	ChangeNote        string                  `json:"change_note,omitempty"`
	ClearChangeNote   bool                    `json:"-"`
	Documents         []DocumentManifestEntry `json:"documents,omitempty"`
}

// UpsertBundleMetadataResponse is returned by Client.UpsertBundleMetadata.
type UpsertBundleMetadataResponse struct {
	CacheID       string `json:"cache_id"`
	BundleID      string `json:"bundle_id"`
	BundleVersion string `json:"bundle_version,omitempty"`
	Updated       bool   `json:"updated"`
}

// GoldenLockRecord is the active Golden Lock snapshot for a bundle.
type GoldenLockRecord struct {
	CacheID       string `json:"cache_id"`
	BundleID      string `json:"bundle_id"`
	Locked        bool   `json:"locked"`
	GoldenVersion string `json:"golden_version,omitempty"`
	VersionHash   string `json:"version_hash,omitempty"`
	LockRevision  uint64 `json:"lock_revision"`
	EntryCount    uint64 `json:"entry_count"`
	LockedAt      string `json:"locked_at,omitempty"`
	LockedBy      *Actor `json:"locked_by,omitempty"`
	Reason        string `json:"reason,omitempty"`
}

// GoldenLockRequest is the input for POST /v1/caches/{cache_id}/golden-lock/lock.
type GoldenLockRequest struct {
	BundleID            string `json:"bundle_id"`
	BundleVersion       string `json:"bundle_version"`
	ExpectedVersionHash string `json:"expected_version_hash,omitempty"`
	Reason              string `json:"reason,omitempty"`
}

// GoldenFreezeRequest is the input for POST /v1/caches/{cache_id}/golden-lock/freeze
// and /golden-lock/unfreeze.
type GoldenFreezeRequest struct {
	BundleID      string `json:"bundle_id"`
	BundleVersion string `json:"bundle_version"`
	Reason        string `json:"reason,omitempty"`
}

// GoldenFreezeResponse is returned by Client.GoldenFreeze and Client.GoldenUnfreeze.
type GoldenFreezeResponse struct {
	CacheID         string `json:"cache_id"`
	BundleID        string `json:"bundle_id"`
	BundleVersion   string `json:"bundle_version"`
	FrozenForReview bool   `json:"frozen_for_review"`
	VersionHash     string `json:"version_hash"`
	EntryCount      uint64 `json:"entry_count"`
	FrozenAt        string `json:"frozen_at,omitempty"`
}

// GoldenApproveRequest is the input for POST /v1/caches/{cache_id}/golden-lock/approve.
type GoldenApproveRequest struct {
	BundleID              string  `json:"bundle_id"`
	BundleVersion         string  `json:"bundle_version"`
	ExpectedVersionHash   string  `json:"expected_version_hash"`
	ExpectedGoldenVersion string  `json:"expected_golden_version,omitempty"`
	ExpectedLockRevision  *uint64 `json:"expected_lock_revision,omitempty"`
	AllowMissingKeys      bool    `json:"allow_missing_keys,omitempty"`
	Reason                string  `json:"reason,omitempty"`
}

// GoldenApproveResponse is returned by Client.GoldenApprove.
type GoldenApproveResponse struct {
	GoldenLockRecord
	PreviousGoldenVersion string           `json:"previous_golden_version"`
	Action                GoldenLockAction `json:"action"`
	MissingKeysCount      uint64           `json:"missing_keys_count"`
}

// GoldenUnlockRequest is the input for POST /v1/caches/{cache_id}/golden-lock/unlock.
type GoldenUnlockRequest struct {
	BundleID              string  `json:"bundle_id"`
	ExpectedGoldenVersion string  `json:"expected_golden_version,omitempty"`
	ExpectedLockRevision  *uint64 `json:"expected_lock_revision,omitempty"`
	Reason                string  `json:"reason,omitempty"`
}

// GoldenStatusRequest is the input for POST /v1/caches/{cache_id}/golden-lock/status.
type GoldenStatusRequest struct {
	BundleID   string `json:"bundle_id"`
	Consistent bool   `json:"consistent,omitempty"`
}

// PendingVersionSummary summarizes one staged candidate version awaiting review
// on a Golden-Locked bundle.
type PendingVersionSummary struct {
	BundleVersion   string `json:"bundle_version"`
	EntryCount      uint64 `json:"entry_count"`
	FirstSeenAt     string `json:"first_seen_at"`
	FrozenForReview bool   `json:"frozen_for_review"`
	VersionHash     string `json:"version_hash"`
	VersionLabel    string `json:"version_label,omitempty"`
	ChangeNote      string `json:"change_note,omitempty"`
}

// GoldenStatusResponse is returned by Client.GoldenStatus.
type GoldenStatusResponse struct {
	GoldenLockRecord
	PendingVersions  []PendingVersionSummary `json:"pending_versions,omitempty"`
	RollbackVersions []PendingVersionSummary `json:"rollback_versions,omitempty"`
}

// GoldenListRequest is the input for POST /v1/caches/{cache_id}/golden-lock/list.
type GoldenListRequest struct {
	Match       string `json:"match,omitempty"`
	PendingOnly bool   `json:"pending_only,omitempty"`
	Limit       int    `json:"limit,omitempty"`
	Cursor      string `json:"cursor,omitempty"`
	Consistent  bool   `json:"consistent,omitempty"`
}

// GoldenLockStatusSummary is one locked-bundle summary row returned by Client.GoldenList.
type GoldenLockStatusSummary struct {
	BundleID             string                 `json:"bundle_id"`
	Title                string                 `json:"title,omitempty"`
	GoldenVersion        string                 `json:"golden_version"`
	LockRevision         uint64                 `json:"lock_revision"`
	EntryCount           uint64                 `json:"entry_count"`
	LockedAt             string                 `json:"locked_at"`
	PendingVersionCount  uint64                 `json:"pending_version_count"`
	NewestPendingVersion *PendingVersionSummary `json:"newest_pending_version,omitempty"`
}

// GoldenReviewRequest is the input for POST /v1/caches/{cache_id}/golden-lock/review.
//
// IncludeAnswers defaults to true on the server when nil; set Ptr(false) for
// metadata-only change review without fetching or decrypting answers.
type GoldenReviewRequest struct {
	BundleID         string               `json:"bundle_id"`
	CandidateVersion string               `json:"candidate_version"`
	StatusFilter     []GoldenReviewStatus `json:"status_filter,omitempty"`
	Match            string               `json:"match,omitempty"`
	IncludeAnswers   *bool                `json:"include_answers,omitempty"`
	Limit            int                  `json:"limit,omitempty"`
	Cursor           string               `json:"cursor,omitempty"`
	Consistent       bool                 `json:"consistent,omitempty"`
}

// GoldenReviewSummary holds aggregate counters and integrity fingerprints for a Change Review.
type GoldenReviewSummary struct {
	GoldenVersion            string `json:"golden_version"`
	GoldenVersionHash        string `json:"golden_version_hash"`
	CandidateVersion         string `json:"candidate_version"`
	CandidateVersionHash     string `json:"candidate_version_hash"`
	CandidateFrozenForReview bool   `json:"candidate_frozen_for_review"`
	GoldenEntryCount         uint64 `json:"golden_entry_count"`
	CandidateEntryCount      uint64 `json:"candidate_entry_count"`
	UnchangedCount           uint64 `json:"unchanged_count"`
	ChangedCount             uint64 `json:"changed_count"`
	MissingInCandidateCount  uint64 `json:"missing_in_candidate_count"`
	AddedInCandidateCount    uint64 `json:"added_in_candidate_count"`
	ReadyToApprove           bool   `json:"ready_to_approve"`
}

// GoldenReviewSide holds the entry snapshot for one side (golden or candidate)
// of a Change Review item.
type GoldenReviewSide struct {
	Answer       *string     `json:"answer,omitempty"`
	AnswerDigest string      `json:"answer_digest"`
	AnswerBytes  int         `json:"answer_bytes"`
	ETag         string      `json:"etag"`
	Revision     uint64      `json:"revision"`
	TrustStatus  TrustStatus `json:"trust_status,omitempty"`
	UpdatedAt    string      `json:"updated_at"`
}

// GoldenReviewItem is one question comparison row inside a Change Review page.
type GoldenReviewItem struct {
	Question  string             `json:"question"`
	Status    GoldenReviewStatus `json:"status"`
	Golden    *GoldenReviewSide  `json:"golden,omitempty"`
	Candidate *GoldenReviewSide  `json:"candidate,omitempty"`
	TextDiff  *TextDiffPayload   `json:"text_diff,omitempty"`
}

// GoldenReviewResponse is returned by Client.GoldenReview.
type GoldenReviewResponse struct {
	CacheID       string              `json:"cache_id"`
	Encrypted     bool                `json:"encrypted"`
	BundleID      string              `json:"bundle_id"`
	Summary       GoldenReviewSummary `json:"summary"`
	DocumentDiffs []DocumentDiffItem  `json:"document_diffs,omitempty"`
	Items         []GoldenReviewItem  `json:"items"`
	NextCursor    string              `json:"next_cursor,omitempty"`
}

// GoldenHistoryRequest is the input for POST /v1/caches/{cache_id}/golden-lock/history.
type GoldenHistoryRequest struct {
	BundleID   string `json:"bundle_id"`
	Limit      int    `json:"limit,omitempty"`
	Cursor     string `json:"cursor,omitempty"`
	Consistent bool   `json:"consistent,omitempty"`
}

// GoldenLockHistoryRecord is one immutable audit timeline row for a Golden Lock transition.
type GoldenLockHistoryRecord struct {
	ID           string           `json:"id"`
	Action       GoldenLockAction `json:"action"`
	FromVersion  string           `json:"from_version,omitempty"`
	ToVersion    string           `json:"to_version,omitempty"`
	VersionHash  string           `json:"version_hash,omitempty"`
	LockRevision uint64           `json:"lock_revision"`
	Actor        Actor            `json:"actor"`
	Reason       string           `json:"reason,omitempty"`
	CreatedAt    string           `json:"created_at"`
}

// GoldenCopyVersionRequest is the input for POST /v1/caches/{cache_id}/golden-lock/copy-version.
//
// When Questions is nil, all entries in FromVersion are copied. When Questions
// is a non-nil empty slice ([]string{}), zero entries are copied.
type GoldenCopyVersionRequest struct {
	BundleID    string   `json:"bundle_id"`
	FromVersion string   `json:"from_version"`
	ToVersion   string   `json:"to_version"`
	Questions   []string `json:"questions,omitempty"`
	Overwrite   bool     `json:"overwrite,omitempty"`
}

// GoldenCopyVersionResponse is returned by Client.GoldenCopyVersion.
type GoldenCopyVersionResponse struct {
	CacheID       string `json:"cache_id"`
	BundleID      string `json:"bundle_id"`
	FromVersion   string `json:"from_version"`
	ToVersion     string `json:"to_version"`
	CopiedCount   uint64 `json:"copied_count"`
	SkippedCount  uint64 `json:"skipped_count"`
	ToVersionHash string `json:"to_version_hash"`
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
	Provenance      *EntryProvenance
}

// GetOrSetRequest configures a fail-open read-through lookup.
type GetOrSetRequest struct {
	BundleID         string
	BundleVersion    string
	Question         string
	Consistent       bool
	BypassGoldenLock bool
	Documents        []DocumentManifestEntry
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
