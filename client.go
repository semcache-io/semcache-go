package semcache

import (
	"context"
	"encoding/base64"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const maxRegionCacheEntries = 1024

// Client is a low-level Semcache API client. It is safe for concurrent use by
// multiple goroutines.
type Client struct {
	baseURL               string
	apiKey                string
	keyring               *Keyring
	callTimeout           time.Duration
	getTimeout            time.Duration
	retry                 RetryPolicy
	followRegionRedirects bool
	httpClient            *http.Client

	regionMu        sync.RWMutex
	regionEndpoints map[string]string
	regionOrder     []string
}

// NewClient constructs a new Semcache API client using functional options.
func NewClient(opts ...ClientOption) (*Client, error) {
	cfg := clientConfig{
		callTimeout: DefaultCallTimeout,
		getTimeout:  DefaultGetTimeout,
		retry: RetryPolicy{
			MaxAttempts:    DefaultMaxAttempts,
			InitialBackoff: DefaultInitialBackoff,
			MaxBackoff:     DefaultMaxBackoff,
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

	baseURL, err := resolveEndpoint(&cfg)
	if err != nil {
		return nil, err
	}
	if cfg.callTimeout <= 0 {
		return nil, fmt.Errorf("semcache: call timeout must be > 0 (got %s)", cfg.callTimeout)
	}
	if cfg.getTimeout <= 0 {
		return nil, fmt.Errorf("semcache: get timeout must be > 0 (got %s)", cfg.getTimeout)
	}
	if err := validateRetryPolicy(cfg.retry); err != nil {
		return nil, err
	}
	if cfg.hasHTTP && cfg.httpClient == nil {
		return nil, fmt.Errorf("semcache: http client must not be nil")
	}
	if cfg.apiKey != "" {
		for i := 0; i < len(cfg.apiKey); i++ {
			b := cfg.apiKey[i]
			if b < 0x21 || b > 0x7E {
				return nil, invalidInputError(
					"api_key must contain only visible ASCII characters (no whitespace or control characters)",
					FieldError{Field: "api_key", Message: "contains invalid characters"},
				)
			}
		}
	}
	if cfg.keyring != nil {
		if err := cfg.keyring.validate(); err != nil {
			return nil, err
		}
	}

	return &Client{
		baseURL:               baseURL,
		apiKey:                cfg.apiKey,
		keyring:               cfg.keyring,
		callTimeout:           cfg.callTimeout,
		getTimeout:            cfg.getTimeout,
		retry:                 cfg.retry,
		followRegionRedirects: cfg.followRegionRedirects,
		httpClient:            cloneHTTPClientNoRedirect(cfg.httpClient),
		regionEndpoints:       make(map[string]string),
	}, nil
}

func (c *Client) lookupRegionEndpoint(cacheID string) (string, bool) {
	c.regionMu.RLock()
	ep, ok := c.regionEndpoints[cacheID]
	c.regionMu.RUnlock()
	return ep, ok
}

func (c *Client) rememberRegionEndpoint(cacheID, endpoint string) {
	c.regionMu.Lock()
	defer c.regionMu.Unlock()
	if _, exists := c.regionEndpoints[cacheID]; exists {
		c.regionEndpoints[cacheID] = endpoint
		return
	}
	if len(c.regionEndpoints) >= maxRegionCacheEntries && len(c.regionOrder) > 0 {
		oldest := c.regionOrder[0]
		c.regionOrder = c.regionOrder[1:]
		delete(c.regionEndpoints, oldest)
	}
	c.regionEndpoints[cacheID] = endpoint
	c.regionOrder = append(c.regionOrder, cacheID)
}

func (c *Client) forgetRegionEndpoint(cacheID string) {
	c.regionMu.Lock()
	defer c.regionMu.Unlock()
	if _, exists := c.regionEndpoints[cacheID]; !exists {
		return
	}
	delete(c.regionEndpoints, cacheID)
	for i, id := range c.regionOrder {
		if id == cacheID {
			c.regionOrder = append(c.regionOrder[:i], c.regionOrder[i+1:]...)
			break
		}
	}
}

// Endpoint returns the resolved API base URL used by the client.
func (c *Client) Endpoint() string {
	return c.baseURL
}

// String redacts credentials and encryption keys when formatting a *Client.
func (c *Client) String() string {
	if c == nil {
		return "<nil>"
	}
	return fmt.Sprintf("Client{endpoint:%q, apiKey:<redacted>, hasKeyring:%t}", c.baseURL, c.keyring != nil)
}

// GoString redacts credentials and encryption keys for %#v formatting.
func (c *Client) GoString() string {
	return c.String()
}

// LogValue redacts credentials and encryption keys when logging a *Client with log/slog.
func (c *Client) LogValue() slog.Value {
	if c == nil {
		return slog.StringValue("<nil>")
	}
	return slog.GroupValue(
		slog.String("endpoint", c.baseURL),
		slog.Bool("has_api_key", c.apiKey != ""),
		slog.Bool("has_keyring", c.keyring != nil),
	)
}

func validateUTF8Field(field, value string) error {
	if !utf8.ValidString(value) {
		return invalidInputError(field+" must be valid UTF-8", FieldError{
			Field:   field,
			Message: "must be valid UTF-8",
		})
	}
	return nil
}

func validateProvenanceUTF8(p *EntryProvenance) error {
	if p == nil {
		return nil
	}
	if err := validateUTF8Field("provenance.agent", p.Agent); err != nil {
		return err
	}
	if err := validateUTF8Field("provenance.model", p.Model); err != nil {
		return err
	}
	if err := validateUTF8Field("provenance.prompt_version", p.PromptVersion); err != nil {
		return err
	}
	if err := validateUTF8Field("provenance.trace_id", p.TraceID); err != nil {
		return err
	}
	for i, c := range p.Citations {
		prefix := fmt.Sprintf("provenance.citations[%d].", i)
		if err := validateUTF8Field(prefix+"doc", c.Doc); err != nil {
			return err
		}
		if err := validateUTF8Field(prefix+"section", c.Section); err != nil {
			return err
		}
		if err := validateUTF8Field(prefix+"page", c.Page); err != nil {
			return err
		}
	}
	return nil
}

func validateDocumentsUTF8(docs []DocumentManifestEntry) error {
	for i, d := range docs {
		prefix := fmt.Sprintf("documents[%d].", i)
		if err := validateUTF8Field(prefix+"doc_id", d.DocID); err != nil {
			return err
		}
		if err := validateUTF8Field(prefix+"title", d.Title); err != nil {
			return err
		}
		if err := validateUTF8Field(prefix+"filename", d.Filename); err != nil {
			return err
		}
		if err := validateUTF8Field(prefix+"description", d.Description); err != nil {
			return err
		}
		if err := validateUTF8Field(prefix+"hash", d.Hash); err != nil {
			return err
		}
		if err := validateUTF8Field(prefix+"mime_type", d.MimeType); err != nil {
			return err
		}
		if err := validateUTF8Field(prefix+"source_url", d.SourceURL); err != nil {
			return err
		}
		if err := validateUTF8Field(prefix+"created_at", d.CreatedAt); err != nil {
			return err
		}
		if err := validateUTF8Field(prefix+"updated_at", d.UpdatedAt); err != nil {
			return err
		}
	}
	return nil
}

func checkEncryptionContract(respEncrypted, hasKeyring bool) error {
	if respEncrypted && !hasKeyring {
		return invalidInputError("cache is encrypted, but no encryption keyring is configured")
	}
	if !respEncrypted && hasKeyring {
		return invalidInputError("encryption keyring is configured, but server returned a plaintext response; use WithCacheKeyring(nil) for plaintext caches")
	}
	return nil
}

func validateCacheID(cacheID string) error {
	if cacheID == "" || strings.TrimSpace(cacheID) != cacheID {
		return invalidInputError("cache_id must not be empty or have surrounding whitespace", FieldError{
			Field:   "cache_id",
			Message: "must not be empty",
		})
	}
	for _, r := range cacheID {
		if r == '/' || r == '?' || r == '#' || unicode.IsControl(r) {
			return invalidInputError("cache_id contains invalid characters", FieldError{
				Field:   "cache_id",
				Message: "contains invalid characters",
			})
		}
	}
	return nil
}

func cachePath(cacheID, action string) string {
	return "/v1/caches/" + url.PathEscape(cacheID) + "/" + action
}

func validateSetRequest(req SetRequest) error {
	if req.ExpireInSeconds > 0 && req.ExpireAt != nil {
		return invalidInputError(
			"expire_in_seconds and expire_at are mutually exclusive",
			FieldError{Field: "expire_in_seconds", Message: "cannot be combined with expire_at"},
			FieldError{Field: "expire_at", Message: "cannot be combined with expire_in_seconds"},
		)
	}
	if req.ExpireAt != nil && req.ExpireAt.IsZero() {
		return invalidInputError(
			"expire_at must not be zero",
			FieldError{Field: "expire_at", Message: "must be a non-zero timestamp"},
		)
	}

	if req.IfRevision != nil && *req.IfRevision < 1 {
		return invalidInputError(
			"if_revision must be >= 1",
			FieldError{Field: "if_revision", Message: "must be >= 1"},
		)
	}

	condCount := 0
	if req.OnlyIfNew {
		condCount++
	}
	if req.IfMatch != "" {
		condCount++
	}
	if req.IfRevision != nil {
		condCount++
	}
	if condCount > 1 {
		return invalidInputError(
			"only_if_new, if_match, and if_revision are mutually exclusive",
			FieldError{Field: "only_if_new", Message: "at most one conditional precondition may be set"},
		)
	}
	return nil
}

type wireCandidate struct {
	Question    string           `json:"question"`
	Answer      string           `json:"answer"`
	ETag        string           `json:"etag"`
	Revision    *uint64          `json:"revision"`
	Probability float64          `json:"probability"`
	MatchedBy   MatchedBy        `json:"matched_by"`
	TrustStatus TrustStatus      `json:"trust_status"`
	Provenance  *EntryProvenance `json:"provenance"`
}

type wireGetResponse struct {
	CacheID             string              `json:"cache_id"`
	Encrypted           bool                `json:"encrypted"`
	ServedBundleVersion string              `json:"served_bundle_version"`
	ServedBundleID      string              `json:"served_bundle_id"`
	GoldenLock          *GoldenLockMeta     `json:"golden_lock"`
	StageCandidate      *StageCandidateHint `json:"stage_candidate"`
	Candidates          []wireCandidate     `json:"candidates"`
	Reason              NoCandidatesReason  `json:"reason"`
}

type wireSetRequest struct {
	BundleID        string                   `json:"bundle_id"`
	BundleVersion   string                   `json:"bundle_version,omitempty"`
	Question        string                   `json:"question"`
	Answer          string                   `json:"answer"`
	AnswerEncrypted *bool                    `json:"answer_encrypted,omitempty"`
	OnlyIfNew       bool                     `json:"only_if_new,omitempty"`
	IfMatch         string                   `json:"if_match,omitempty"`
	IfRevision      *uint64                  `json:"if_revision,omitempty"`
	ExpireInSeconds uint64                   `json:"expire_in_seconds,omitempty"`
	ExpireAt        string                   `json:"expire_at,omitempty"`
	Provenance      *EntryProvenance         `json:"provenance,omitempty"`
	Documents       *[]DocumentManifestEntry `json:"documents,omitempty"`
}

type wireSetResponse struct {
	CacheID       string  `json:"cache_id"`
	Stored        bool    `json:"stored"`
	ETag          string  `json:"etag"`
	Revision      *uint64 `json:"revision"`
	BundleVersion string  `json:"bundle_version"`
}

type wireDeleteRequest struct {
	BundleID      string  `json:"bundle_id"`
	BundleVersion string  `json:"bundle_version,omitempty"`
	Question      string  `json:"question"`
	IfRevision    *uint64 `json:"if_revision,omitempty"`
}

type wireDeleteBundleRequest struct {
	BundleID string `json:"bundle_id"`
}

type wireDiffSide struct {
	BundleVersion string             `json:"bundle_version"`
	Candidate     *wireCandidate     `json:"candidate"`
	AnswerDigest  string             `json:"answer_digest"`
	Reason        NoCandidatesReason `json:"reason"`
}

type wireDiffResponse struct {
	CacheID       string       `json:"cache_id"`
	Encrypted     bool         `json:"encrypted"`
	Question      string       `json:"question"`
	From          wireDiffSide `json:"from"`
	To            wireDiffSide `json:"to"`
	AnswerChanged *bool        `json:"answer_changed"`
}

type wireEntryRecord struct {
	ID                 string           `json:"id"`
	BundleID           string           `json:"bundle_id"`
	BundleVersion      string           `json:"bundle_version"`
	Question           string           `json:"question"`
	Answer             *string          `json:"answer"`
	AnswerBytes        int              `json:"answer_bytes"`
	ETag               string           `json:"etag"`
	Revision           *uint64          `json:"revision"`
	TrustStatus        TrustStatus      `json:"trust_status"`
	VerifiedBy         *Actor           `json:"verified_by"`
	VerifiedAt         string           `json:"verified_at"`
	VerificationReason string           `json:"verification_reason"`
	Provenance         *EntryProvenance `json:"provenance"`
	Hits30d            *uint64          `json:"hits_30d"`
	PendingV2Update    *bool            `json:"pending_v2_update"`
	CreatedAt          string           `json:"created_at"`
	UpdatedAt          string           `json:"updated_at"`
	ExpiresAt          string           `json:"expires_at"`
}

type wireListEntriesResponse struct {
	CacheID    string            `json:"cache_id"`
	Encrypted  bool              `json:"encrypted"`
	Items      []wireEntryRecord `json:"items"`
	NextCursor string            `json:"next_cursor"`
}

func decryptAnswerBase64(encoded string, keyring *Keyring, binding AnswerBinding) (string, bool) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil {
		return "", false
	}
	plaintext, err := DecryptAnswer(keyring, binding, raw)
	if err != nil {
		return "", false
	}
	return plaintext, true
}

func mapWireCandidate(
	w wireCandidate,
	encrypted bool,
	keyring *Keyring,
	cacheID, bundleID, bundleVersion string,
) (Candidate, bool) {
	answer := w.Answer
	if encrypted && keyring != nil {
		decrypted, ok := decryptAnswerBase64(answer, keyring, AnswerBinding{
			CacheID:       cacheID,
			BundleID:      bundleID,
			BundleVersion: bundleVersion,
			Question:      w.Question,
		})
		if !ok {
			return Candidate{}, false
		}
		answer = decrypted
	}
	rev := uint64(1)
	if w.Revision != nil {
		rev = *w.Revision
	}
	trustStatus := w.TrustStatus
	if trustStatus == "" {
		trustStatus = TrustStatusAutoCached
	}
	return Candidate{
		Question:    w.Question,
		Answer:      answer,
		ETag:        w.ETag,
		Revision:    rev,
		Probability: w.Probability,
		MatchedBy:   w.MatchedBy,
		TrustStatus: trustStatus,
		Provenance:  w.Provenance,
	}, true
}

// ListRegions calls GET /v1/regions and returns available cache regions and endpoints.
func (c *Client) ListRegions(ctx context.Context) (*RegionsResponse, error) {
	var resp RegionsResponse
	if err := c.doJSON(ctx, http.MethodGet, "/v1/regions", nil, &resp, true, c.callTimeout); err != nil {
		return nil, err
	}
	if resp.Regions == nil {
		resp.Regions = []RegionInfo{}
	}
	return &resp, nil
}

// Get calls POST /v1/caches/{cache_id}/get to look up semantically or exactly
// matching cached answers.
func (c *Client) Get(ctx context.Context, cacheID string, req GetRequest) (*GetResponse, error) {
	return c.getWithConfig(ctx, cacheID, req, c.keyring, c.callTimeout)
}

func (c *Client) getWithConfig(
	ctx context.Context,
	cacheID string,
	req GetRequest,
	keyring *Keyring,
	timeout time.Duration,
) (*GetResponse, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_version", req.BundleVersion); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("question", req.Question); err != nil {
		return nil, err
	}
	if req.K < 0 {
		return nil, invalidInputError("k must be >= 0", FieldError{Field: "k", Message: "must be >= 0"})
	}
	req.Question = SanitizeQuestion(req.Question)

	var wire wireGetResponse
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "get"), req, &wire, true, "", timeout); err != nil {
		return nil, err
	}
	if err := checkEncryptionContract(wire.Encrypted, keyring != nil); err != nil {
		return nil, err
	}

	effectiveBundleID := wire.ServedBundleID
	if effectiveBundleID == "" {
		effectiveBundleID = req.BundleID
	}
	effectiveVersion := wire.ServedBundleVersion
	if effectiveVersion == "" {
		effectiveVersion = req.BundleVersion
	}
	if effectiveVersion == "" {
		effectiveVersion = DefaultBundleVersion
	}

	candidates := make([]Candidate, 0, len(wire.Candidates))
	for _, raw := range wire.Candidates {
		if mapped, ok := mapWireCandidate(raw, wire.Encrypted, keyring, cacheID, effectiveBundleID, effectiveVersion); ok {
			candidates = append(candidates, mapped)
		}
	}

	return &GetResponse{
		CacheID:             wire.CacheID,
		Encrypted:           wire.Encrypted,
		ServedBundleVersion: effectiveVersion,
		ServedBundleID:      wire.ServedBundleID,
		GoldenLock:          wire.GoldenLock,
		StageCandidate:      wire.StageCandidate,
		Candidates:          candidates,
		Reason:              wire.Reason,
	}, nil
}

// Set calls POST /v1/caches/{cache_id}/set to store a cached answer.
// If the client has a Keyring configured, the answer is encrypted locally with
// AES-256-GCM before leaving the process.
func (c *Client) Set(ctx context.Context, cacheID string, req SetRequest) (*SetResponse, error) {
	return c.setWithConfig(ctx, cacheID, req, c.keyring)
}

func (c *Client) setWithConfig(
	ctx context.Context,
	cacheID string,
	req SetRequest,
	keyring *Keyring,
) (*SetResponse, error) {
	return c.setWithOptions(ctx, cacheID, req, keyring, c.callTimeout, true)
}

func (c *Client) setWithOptions(
	ctx context.Context,
	cacheID string,
	req SetRequest,
	keyring *Keyring,
	timeout time.Duration,
	allowRetry bool,
) (*SetResponse, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_version", req.BundleVersion); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("question", req.Question); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("answer", req.Answer); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("if_match", req.IfMatch); err != nil {
		return nil, err
	}
	if err := validateProvenanceUTF8(req.Provenance); err != nil {
		return nil, err
	}
	if err := validateDocumentsUTF8(req.Documents); err != nil {
		return nil, err
	}
	if err := validateSetRequest(req); err != nil {
		return nil, err
	}

	req.Question = SanitizeQuestion(req.Question)

	effectiveVersion := req.BundleVersion
	if effectiveVersion == "" {
		effectiveVersion = DefaultBundleVersion
	}

	wireAnswer := req.Answer
	var answerEncrypted *bool
	if keyring != nil {
		payload, err := EncryptAnswer(keyring, AnswerBinding{
			CacheID:       cacheID,
			BundleID:      req.BundleID,
			BundleVersion: effectiveVersion,
			Question:      req.Question,
		}, req.Answer)
		if err != nil {
			return nil, invalidInputError(fmt.Sprintf("encrypt answer: %v", err))
		}
		wireAnswer = base64.StdEncoding.EncodeToString(payload)
		answerEncrypted = Ptr(true)
	}

	body := wireSetRequest{
		BundleID:        req.BundleID,
		BundleVersion:   req.BundleVersion,
		Question:        req.Question,
		Answer:          wireAnswer,
		AnswerEncrypted: answerEncrypted,
		OnlyIfNew:       req.OnlyIfNew,
		IfMatch:         req.IfMatch,
		IfRevision:      req.IfRevision,
		ExpireInSeconds: req.ExpireInSeconds,
		Provenance:      req.Provenance,
	}
	if req.Documents != nil {
		docs := req.Documents
		body.Documents = &docs
	}
	if req.ExpireAt != nil {
		body.ExpireAt = req.ExpireAt.UTC().Format(time.RFC3339Nano)
	}

	isConditional := req.OnlyIfNew || req.IfMatch != "" || req.IfRevision != nil
	var wire wireSetResponse
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "set"), body, &wire, allowRetry && !isConditional, newIdempotencyKey(), timeout); err != nil {
		return nil, err
	}

	var rev uint64
	if wire.Revision != nil {
		rev = *wire.Revision
	}
	return &SetResponse{
		CacheID:       wire.CacheID,
		Stored:        wire.Stored,
		ETag:          wire.ETag,
		Revision:      rev,
		BundleVersion: wire.BundleVersion,
	}, nil
}

// Delete calls POST /v1/caches/{cache_id}/delete to remove a single cached entry.
func (c *Client) Delete(ctx context.Context, cacheID string, req DeleteRequest) (*DeleteResponse, error) {
	return c.deleteEntry(ctx, cacheID, req, nil)
}

// DeleteIfRevision calls POST /v1/caches/{cache_id}/delete with an optimistic
// concurrency revision guard (>= 1). Returns Deleted=false when the entry is
// absent or its live revision no longer matches, and never retries automatically.
func (c *Client) DeleteIfRevision(ctx context.Context, cacheID string, req DeleteRequest, revision uint64) (*DeleteResponse, error) {
	if revision < 1 {
		return nil, invalidInputError(
			"if_revision must be >= 1",
			FieldError{Field: "if_revision", Message: "must be >= 1"},
		)
	}
	return c.deleteEntry(ctx, cacheID, req, &revision)
}

func (c *Client) deleteEntry(ctx context.Context, cacheID string, req DeleteRequest, ifRevision *uint64) (*DeleteResponse, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_version", req.BundleVersion); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("question", req.Question); err != nil {
		return nil, err
	}
	body := wireDeleteRequest{
		BundleID:      req.BundleID,
		BundleVersion: req.BundleVersion,
		Question:      SanitizeQuestion(req.Question),
		IfRevision:    ifRevision,
	}
	var resp DeleteResponse
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "delete"), body, &resp, ifRevision == nil, newIdempotencyKey(), c.callTimeout); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DeleteBundle calls POST /v1/caches/{cache_id}/delete-bundle to invalidate
// all cached entries and versions under bundleID.
func (c *Client) DeleteBundle(ctx context.Context, cacheID string, bundleID string) (*DeleteBundleResponse, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", bundleID); err != nil {
		return nil, err
	}
	var resp DeleteBundleResponse
	body := wireDeleteBundleRequest{BundleID: bundleID}
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "delete-bundle"), body, &resp, true, newIdempotencyKey(), c.callTimeout); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Diff calls POST /v1/caches/{cache_id}/diff to compare cached answers for a
// question across two bundle versions. When the cache is encrypted and a
// Keyring is configured, both sides are decrypted locally and AnswerChanged is
// recomputed from the decrypted answers.
func (c *Client) Diff(ctx context.Context, cacheID string, req DiffRequest) (*DiffResponse, error) {
	return c.diffWithConfig(ctx, cacheID, req, c.keyring)
}

func (c *Client) diffWithConfig(
	ctx context.Context,
	cacheID string,
	req DiffRequest,
	keyring *Keyring,
) (*DiffResponse, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("from_version", req.FromVersion); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("to_version", req.ToVersion); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("question", req.Question); err != nil {
		return nil, err
	}
	req.Question = SanitizeQuestion(req.Question)

	var wire wireDiffResponse
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "diff"), req, &wire, true, "", c.callTimeout); err != nil {
		return nil, err
	}
	if err := checkEncryptionContract(wire.Encrypted, keyring != nil); err != nil {
		return nil, err
	}

	mapSide := func(side wireDiffSide, requestedVer string) DiffSide {
		var cand *Candidate
		if side.Candidate != nil {
			if mapped, ok := mapWireCandidate(*side.Candidate, wire.Encrypted, keyring, cacheID, req.BundleID, requestedVer); ok {
				cand = &mapped
			}
		}
		return DiffSide{
			BundleVersion: side.BundleVersion,
			Candidate:     cand,
			AnswerDigest:  side.AnswerDigest,
			Reason:        side.Reason,
		}
	}

	fromSide := mapSide(wire.From, req.FromVersion)
	toSide := mapSide(wire.To, req.ToVersion)

	answerChanged := wire.AnswerChanged
	if wire.Encrypted && keyring != nil {
		if fromSide.Candidate != nil && toSide.Candidate != nil {
			changed := fromSide.Candidate.Answer != toSide.Candidate.Answer
			answerChanged = &changed
		} else {
			answerChanged = nil
		}
	}

	return &DiffResponse{
		CacheID:       wire.CacheID,
		Encrypted:     wire.Encrypted,
		Question:      wire.Question,
		From:          fromSide,
		To:            toSide,
		AnswerChanged: answerChanged,
	}, nil
}

// ListEntries calls POST /v1/caches/{cache_id}/entries to return one page of
// active cache entries.
func (c *Client) ListEntries(ctx context.Context, cacheID string, req ListEntriesRequest) (*ListEntriesResponse, error) {
	return c.listEntriesWithConfig(ctx, cacheID, req, c.keyring)
}

func (c *Client) listEntriesWithConfig(
	ctx context.Context,
	cacheID string,
	req ListEntriesRequest,
	keyring *Keyring,
) (*ListEntriesResponse, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_version", req.BundleVersion); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("match", req.Match); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("cursor", req.Cursor); err != nil {
		return nil, err
	}
	if req.Limit < 0 {
		return nil, invalidInputError("limit must be >= 0", FieldError{Field: "limit", Message: "must be >= 0"})
	}

	var wire wireListEntriesResponse
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "entries"), req, &wire, true, "", c.callTimeout); err != nil {
		return nil, err
	}

	hasAnswer := req.IncludeAnswers
	if !hasAnswer {
		for _, raw := range wire.Items {
			if raw.Answer != nil {
				hasAnswer = true
				break
			}
		}
	}
	if hasAnswer {
		if err := checkEncryptionContract(wire.Encrypted, keyring != nil); err != nil {
			return nil, err
		}
	}

	items := make([]EntryRecord, 0, len(wire.Items))
	for _, raw := range wire.Items {
		answer := raw.Answer
		if wire.Encrypted && keyring != nil && answer != nil {
			if decrypted, ok := decryptAnswerBase64(*answer, keyring, AnswerBinding{
				CacheID:       cacheID,
				BundleID:      raw.BundleID,
				BundleVersion: raw.BundleVersion,
				Question:      raw.Question,
			}); ok {
				answer = &decrypted
			} else {
				answer = nil
			}
		}
		rev := uint64(1)
		if raw.Revision != nil {
			rev = *raw.Revision
		}
		trustStatus := raw.TrustStatus
		if trustStatus == "" {
			trustStatus = TrustStatusAutoCached
		}
		items = append(items, EntryRecord{
			ID:                 raw.ID,
			BundleID:           raw.BundleID,
			BundleVersion:      raw.BundleVersion,
			Question:           raw.Question,
			Answer:             answer,
			AnswerBytes:        raw.AnswerBytes,
			ETag:               raw.ETag,
			Revision:           rev,
			TrustStatus:        trustStatus,
			VerifiedBy:         raw.VerifiedBy,
			VerifiedAt:         raw.VerifiedAt,
			VerificationReason: raw.VerificationReason,
			Provenance:         raw.Provenance,
			Hits30d:            raw.Hits30d,
			PendingV2Update:    raw.PendingV2Update,
			CreatedAt:          raw.CreatedAt,
			UpdatedAt:          raw.UpdatedAt,
			ExpiresAt:          raw.ExpiresAt,
		})
	}

	return &ListEntriesResponse{
		CacheID:    wire.CacheID,
		Encrypted:  wire.Encrypted,
		Items:      items,
		NextCursor: wire.NextCursor,
	}, nil
}

// ListBundles calls POST /v1/caches/{cache_id}/bundles to return one page of
// active bundle summaries.
func (c *Client) ListBundles(ctx context.Context, cacheID string, req ListBundlesRequest) (*Page[BundleSummaryRecord], error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("match", req.Match); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("cursor", req.Cursor); err != nil {
		return nil, err
	}
	if req.Limit < 0 {
		return nil, invalidInputError("limit must be >= 0", FieldError{Field: "limit", Message: "must be >= 0"})
	}

	var page Page[BundleSummaryRecord]
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "bundles"), req, &page, true, "", c.callTimeout); err != nil {
		return nil, err
	}
	if page.Items == nil {
		page.Items = []BundleSummaryRecord{}
	}
	return &page, nil
}

// BundleVersions calls POST /v1/caches/{cache_id}/versions to return one page
// of recorded versions for a bundle.
func (c *Client) BundleVersions(ctx context.Context, cacheID string, req VersionsRequest) (*Page[BundleVersionRecord], error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("cursor", req.Cursor); err != nil {
		return nil, err
	}
	if req.Limit < 0 {
		return nil, invalidInputError("limit must be >= 0", FieldError{Field: "limit", Message: "must be >= 0"})
	}

	var page Page[BundleVersionRecord]
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "versions"), req, &page, true, "", c.callTimeout); err != nil {
		return nil, err
	}
	if page.Items == nil {
		page.Items = []BundleVersionRecord{}
	}
	return &page, nil
}
