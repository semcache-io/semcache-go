package semcache

import (
	"context"
	"fmt"
	"iter"
	"net/http"
)

// DeleteVersion calls POST /v1/caches/{cache_id}/delete-version to delete a
// single bundle version and its entries.
func (c *Client) DeleteVersion(ctx context.Context, cacheID string, req DeleteVersionRequest) (*DeleteVersionResponse, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_version", req.BundleVersion); err != nil {
		return nil, err
	}
	var resp DeleteVersionResponse
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "delete-version"), req, &resp, true, newIdempotencyKey(), c.callTimeout); err != nil {
		return nil, err
	}
	return &resp, nil
}

// UpsertBundleMetadata calls POST /v1/caches/{cache_id}/bundles/metadata to
// replace bundle-level catalog metadata (Title, Description, Tags, OwnerTeam —
// all four fields are replaced together; omitted fields clear existing values)
// and/or update version-level labels, change notes, and document manifests.
func (c *Client) UpsertBundleMetadata(ctx context.Context, cacheID string, req UpsertBundleMetadataRequest) (*UpsertBundleMetadataResponse, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_version", req.BundleVersion); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("title", req.Title); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("description", req.Description); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("owner_team", req.OwnerTeam); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("version_label", req.VersionLabel); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("change_note", req.ChangeNote); err != nil {
		return nil, err
	}
	for i, tag := range req.Tags {
		if err := validateUTF8Field(fmt.Sprintf("tags[%d]", i), tag); err != nil {
			return nil, err
		}
	}
	if err := validateDocumentsUTF8(req.Documents); err != nil {
		return nil, err
	}

	if req.ClearVersionLabel && req.VersionLabel != "" {
		return nil, invalidInputError("version_label and ClearVersionLabel cannot both be set", FieldError{
			Field:   "version_label",
			Message: "cannot set both VersionLabel and ClearVersionLabel",
		})
	}
	if req.ClearChangeNote && req.ChangeNote != "" {
		return nil, invalidInputError("change_note and ClearChangeNote cannot both be set", FieldError{
			Field:   "change_note",
			Message: "cannot set both ChangeNote and ClearChangeNote",
		})
	}

	type wireUpsertBundleMetadataRequest struct {
		BundleID      string                   `json:"bundle_id"`
		BundleVersion string                   `json:"bundle_version,omitempty"`
		Title         string                   `json:"title,omitempty"`
		Description   string                   `json:"description,omitempty"`
		Tags          *[]string                `json:"tags,omitempty"`
		OwnerTeam     string                   `json:"owner_team,omitempty"`
		VersionLabel  *string                  `json:"version_label,omitempty"`
		ChangeNote    *string                  `json:"change_note,omitempty"`
		Documents     *[]DocumentManifestEntry `json:"documents,omitempty"`
	}
	wireReq := wireUpsertBundleMetadataRequest{
		BundleID:      req.BundleID,
		BundleVersion: req.BundleVersion,
		Title:         req.Title,
		Description:   req.Description,
		OwnerTeam:     req.OwnerTeam,
	}
	if req.ClearVersionLabel {
		empty := ""
		wireReq.VersionLabel = &empty
	} else if req.VersionLabel != "" {
		v := req.VersionLabel
		wireReq.VersionLabel = &v
	}
	if req.ClearChangeNote {
		empty := ""
		wireReq.ChangeNote = &empty
	} else if req.ChangeNote != "" {
		v := req.ChangeNote
		wireReq.ChangeNote = &v
	}
	if req.Tags != nil {
		tags := req.Tags
		wireReq.Tags = &tags
	}
	if req.Documents != nil {
		docs := req.Documents
		wireReq.Documents = &docs
	}

	var resp UpsertBundleMetadataResponse
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "bundles/metadata"), wireReq, &resp, false, "", c.callTimeout); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GoldenLock calls POST /v1/caches/{cache_id}/golden-lock/lock to pin a bundle
// to a Golden version.
func (c *Client) GoldenLock(ctx context.Context, cacheID string, req GoldenLockRequest) (*GoldenLockRecord, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_version", req.BundleVersion); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("expected_version_hash", req.ExpectedVersionHash); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("reason", req.Reason); err != nil {
		return nil, err
	}

	var resp GoldenLockRecord
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "golden-lock/lock"), req, &resp, false, "", c.callTimeout); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GoldenApprove calls POST /v1/caches/{cache_id}/golden-lock/approve to promote
// a reviewed candidate version (or roll back to a prior version) as the active
// Golden version.
func (c *Client) GoldenApprove(ctx context.Context, cacheID string, req GoldenApproveRequest) (*GoldenApproveResponse, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_version", req.BundleVersion); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("expected_version_hash", req.ExpectedVersionHash); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("expected_golden_version", req.ExpectedGoldenVersion); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("reason", req.Reason); err != nil {
		return nil, err
	}

	var resp GoldenApproveResponse
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "golden-lock/approve"), req, &resp, false, "", c.callTimeout); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GoldenUnlock calls POST /v1/caches/{cache_id}/golden-lock/unlock to remove
// the active Golden Lock from a bundle.
func (c *Client) GoldenUnlock(ctx context.Context, cacheID string, req GoldenUnlockRequest) (*GoldenLockRecord, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("expected_golden_version", req.ExpectedGoldenVersion); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("reason", req.Reason); err != nil {
		return nil, err
	}

	var resp GoldenLockRecord
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "golden-lock/unlock"), req, &resp, false, "", c.callTimeout); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GoldenFreeze calls POST /v1/caches/{cache_id}/golden-lock/freeze to freeze a
// candidate bundle version for change review and compute its integrity hash.
func (c *Client) GoldenFreeze(ctx context.Context, cacheID string, req GoldenFreezeRequest) (*GoldenFreezeResponse, error) {
	return c.goldenFreezeAction(ctx, cacheID, "golden-lock/freeze", req)
}

// GoldenUnfreeze calls POST /v1/caches/{cache_id}/golden-lock/unfreeze to
// reopen a frozen candidate bundle version for edits.
func (c *Client) GoldenUnfreeze(ctx context.Context, cacheID string, req GoldenFreezeRequest) (*GoldenFreezeResponse, error) {
	return c.goldenFreezeAction(ctx, cacheID, "golden-lock/unfreeze", req)
}

func (c *Client) goldenFreezeAction(ctx context.Context, cacheID, action string, req GoldenFreezeRequest) (*GoldenFreezeResponse, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_version", req.BundleVersion); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("reason", req.Reason); err != nil {
		return nil, err
	}

	var resp GoldenFreezeResponse
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, action), req, &resp, false, "", c.callTimeout); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GoldenStatus calls POST /v1/caches/{cache_id}/golden-lock/status to inspect
// a bundle's Golden Lock state and pending candidate versions.
func (c *Client) GoldenStatus(ctx context.Context, cacheID string, req GoldenStatusRequest) (*GoldenStatusResponse, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}

	var resp GoldenStatusResponse
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "golden-lock/status"), req, &resp, true, "", c.callTimeout); err != nil {
		return nil, err
	}
	if resp.PendingVersions == nil {
		resp.PendingVersions = []PendingVersionSummary{}
	}
	if resp.RollbackVersions == nil {
		resp.RollbackVersions = []PendingVersionSummary{}
	}
	return &resp, nil
}

// GoldenList calls POST /v1/caches/{cache_id}/golden-lock/list to return one
// page of Golden-Locked bundle summaries.
func (c *Client) GoldenList(ctx context.Context, cacheID string, req GoldenListRequest) (*Page[GoldenLockStatusSummary], error) {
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

	var page Page[GoldenLockStatusSummary]
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "golden-lock/list"), req, &page, true, "", c.callTimeout); err != nil {
		return nil, err
	}
	if page.Items == nil {
		page.Items = []GoldenLockStatusSummary{}
	}
	return &page, nil
}

// IterGoldenList returns a Go 1.24 iterator that automatically walks cursor
// pages returned by POST /v1/caches/{cache_id}/golden-lock/list.
func (c *Client) IterGoldenList(ctx context.Context, cacheID string, req GoldenListRequest) iter.Seq2[GoldenLockStatusSummary, error] {
	return paginateSeq(ctx, req.Cursor, func(cursor string) ([]GoldenLockStatusSummary, string, error) {
		pageReq := req
		pageReq.Cursor = cursor
		page, err := c.GoldenList(ctx, cacheID, pageReq)
		if err != nil {
			return nil, "", err
		}
		return page.Items, page.NextCursor, nil
	})
}

// GoldenReview calls POST /v1/caches/{cache_id}/golden-lock/review to compare
// the active Golden version against a candidate version. When the cache is
// client-side encrypted and a Keyring is configured, each side's answer is
// decrypted locally using its respective bundle version in the AAD.
func (c *Client) GoldenReview(ctx context.Context, cacheID string, req GoldenReviewRequest) (*GoldenReviewResponse, error) {
	return c.goldenReviewWithConfig(ctx, cacheID, req, c.keyring)
}

func (c *Client) goldenReviewWithConfig(
	ctx context.Context,
	cacheID string,
	req GoldenReviewRequest,
	keyring *Keyring,
) (*GoldenReviewResponse, error) {
	if err := validateCacheID(cacheID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return nil, err
	}
	if err := validateUTF8Field("candidate_version", req.CandidateVersion); err != nil {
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

	var resp GoldenReviewResponse
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "golden-lock/review"), req, &resp, true, "", c.callTimeout); err != nil {
		return nil, err
	}

	expectAnswers := req.IncludeAnswers == nil || *req.IncludeAnswers
	hasAnswer := expectAnswers
	if !hasAnswer {
		for _, item := range resp.Items {
			if (item.Golden != nil && item.Golden.Answer != nil) ||
				(item.Candidate != nil && item.Candidate.Answer != nil) {
				hasAnswer = true
				break
			}
		}
	}
	if hasAnswer {
		if err := checkEncryptionContract(resp.Encrypted, keyring != nil); err != nil {
			return nil, err
		}
	}

	effectiveBundleID := resp.BundleID
	if effectiveBundleID == "" {
		effectiveBundleID = req.BundleID
	}
	goldenVer := resp.Summary.GoldenVersion
	candVer := resp.Summary.CandidateVersion
	if candVer == "" {
		candVer = req.CandidateVersion
	}

	decryptSide := func(side *GoldenReviewSide, version, question string) {
		if side == nil {
			return
		}
		if side.TrustStatus == "" {
			side.TrustStatus = TrustStatusAutoCached
		}
		if resp.Encrypted && keyring != nil && side.Answer != nil {
			if decrypted, ok := decryptAnswerBase64(*side.Answer, keyring, AnswerBinding{
				CacheID:       cacheID,
				BundleID:      effectiveBundleID,
				BundleVersion: version,
				Question:      question,
			}); ok {
				side.Answer = &decrypted
			} else {
				side.Answer = nil
			}
		}
	}

	for i := range resp.Items {
		decryptSide(resp.Items[i].Golden, goldenVer, resp.Items[i].Question)
		decryptSide(resp.Items[i].Candidate, candVer, resp.Items[i].Question)
	}

	if resp.Items == nil {
		resp.Items = []GoldenReviewItem{}
	}
	if resp.DocumentDiffs == nil {
		resp.DocumentDiffs = []DocumentDiffItem{}
	}
	return &resp, nil
}

// GoldenHistory calls POST /v1/caches/{cache_id}/golden-lock/history to return
// one page of immutable Golden Lock audit history records for a bundle.
func (c *Client) GoldenHistory(ctx context.Context, cacheID string, req GoldenHistoryRequest) (*Page[GoldenLockHistoryRecord], error) {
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

	var page Page[GoldenLockHistoryRecord]
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "golden-lock/history"), req, &page, true, "", c.callTimeout); err != nil {
		return nil, err
	}
	if page.Items == nil {
		page.Items = []GoldenLockHistoryRecord{}
	}
	return &page, nil
}

// IterGoldenHistory returns a Go 1.24 iterator that automatically walks cursor
// pages returned by POST /v1/caches/{cache_id}/golden-lock/history.
func (c *Client) IterGoldenHistory(ctx context.Context, cacheID string, req GoldenHistoryRequest) iter.Seq2[GoldenLockHistoryRecord, error] {
	return paginateSeq(ctx, req.Cursor, func(cursor string) ([]GoldenLockHistoryRecord, string, error) {
		pageReq := req
		pageReq.Cursor = cursor
		page, err := c.GoldenHistory(ctx, cacheID, pageReq)
		if err != nil {
			return nil, "", err
		}
		return page.Items, page.NextCursor, nil
	})
}

// GoldenCopyVersion calls POST /v1/caches/{cache_id}/golden-lock/copy-version
// to copy entries forward from one bundle version into a candidate version.
func (c *Client) GoldenCopyVersion(ctx context.Context, cacheID string, req GoldenCopyVersionRequest) (*GoldenCopyVersionResponse, error) {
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
	type goldenCopyVersionWire struct {
		BundleID    string    `json:"bundle_id"`
		FromVersion string    `json:"from_version"`
		ToVersion   string    `json:"to_version"`
		Questions   *[]string `json:"questions,omitempty"`
		Overwrite   bool      `json:"overwrite,omitempty"`
	}
	wire := goldenCopyVersionWire{
		BundleID:    req.BundleID,
		FromVersion: req.FromVersion,
		ToVersion:   req.ToVersion,
		Overwrite:   req.Overwrite,
	}
	if req.Questions != nil {
		sanitized := make([]string, len(req.Questions))
		for i, q := range req.Questions {
			if err := validateUTF8Field(fmt.Sprintf("questions[%d]", i), q); err != nil {
				return nil, err
			}
			sanitized[i] = SanitizeQuestion(q)
		}
		wire.Questions = &sanitized
	}

	var resp GoldenCopyVersionResponse
	if err := c.doJSONForCache(ctx, cacheID, http.MethodPost, cachePath(cacheID, "golden-lock/copy-version"), wire, &resp, false, "", c.callTimeout); err != nil {
		return nil, err
	}
	return &resp, nil
}
