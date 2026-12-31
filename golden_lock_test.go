package semcache

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestShouldDecryptGoldenLockedAndAliasedReadsUsingServedBundleAAD(t *testing.T) {
	ctx := context.Background()
	key, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	kr, err := NewKeyring(key)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}

	canonicalBundle := "sop/refund-policy"
	aliasBundle := "legacy/returns"
	goldenVersion := "v1"
	requestedVersion := "v2"
	question := "What is the refund window?"
	plaintext := "30 calendar days from delivery."

	// Encrypt answer under the canonical bundle ID and active golden version (v1).
	encPayload, err := EncryptAnswer(kr, AnswerBinding{
		CacheID:       testCacheID,
		BundleID:      canonicalBundle,
		BundleVersion: goldenVersion,
		Question:      question,
	}, plaintext)
	if err != nil {
		t.Fatalf("EncryptAnswer: %v", err)
	}
	encB64 := base64.StdEncoding.EncodeToString(encPayload)

	// Also encrypt a candidate under direct bundle + golden version (no alias).
	encDirectPayload, err := EncryptAnswer(kr, AnswerBinding{
		CacheID:       testCacheID,
		BundleID:      "docs/policy",
		BundleVersion: "v1-golden",
		Question:      question,
	}, "Direct golden answer")
	if err != nil {
		t.Fatalf("EncryptAnswer(direct): %v", err)
	}
	encDirectB64 := base64.StdEncoding.EncodeToString(encDirectPayload)

	// And encrypt under default version for fallback check when server omits served_bundle_version.
	encDefaultPayload, err := EncryptAnswer(kr, AnswerBinding{
		CacheID:       testCacheID,
		BundleID:      "docs/legacy-server",
		BundleVersion: DefaultBundleVersion,
		Question:      question,
	}, "Legacy fallback answer")
	if err != nil {
		t.Fatalf("EncryptAnswer(default): %v", err)
	}
	encDefaultB64 := base64.StdEncoding.EncodeToString(encDefaultPayload)

	var lastReq map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		lastReq = nil
		_ = json.Unmarshal(body, &lastReq)
		w.Header().Set("Content-Type", "application/json")

		switch lastReq["bundle_id"] {
		case aliasBundle:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":              testCacheID,
				"encrypted":             true,
				"served_bundle_version": goldenVersion,
				"served_bundle_id":      canonicalBundle,
				"golden_lock": map[string]any{
					"golden_version": goldenVersion,
					"bypassed":       false,
				},
				"stage_candidate": map[string]any{
					"bundle_version":     requestedVersion,
					"canonical_question": question,
					"needed":             true,
				},
				"candidates": []map[string]any{
					{
						"question":     question,
						"answer":       encB64,
						"etag":         "etag-v1",
						"revision":     4,
						"probability":  0.99,
						"matched_by":   "exact_text",
						"trust_status": "human_verified",
						"provenance": map[string]any{
							"agent":          "support-bot",
							"model":          "model-v2",
							"prompt_version": "p1",
							"citations":      []map[string]any{{"doc": "refunds.pdf", "section": "2.1", "page": "4"}},
							"trace_id":       "trace-abc",
							"custom":         map[string]any{"ticket": "T-42"},
						},
					},
				},
			})
		case "docs/policy":
			// Golden-Locked without alias (served_bundle_id omitted, served_bundle_version=v1-golden).
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":              testCacheID,
				"encrypted":             true,
				"served_bundle_version": "v1-golden",
				"golden_lock": map[string]any{
					"golden_version": "v1-golden",
					"bypassed":       lastReq["bypass_golden_lock"] == true,
				},
				"candidates": []map[string]any{
					{
						"question":    question,
						"answer":      encDirectB64,
						"etag":        "etag-direct",
						"revision":    2,
						"probability": 1.0,
						"matched_by":  "exact_text",
					},
				},
			})
		case "docs/legacy-server":
			// Older server omitting served_bundle_version and served_bundle_id.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":  testCacheID,
				"encrypted": true,
				"candidates": []map[string]any{
					{
						"question":    question,
						"answer":      encDefaultB64,
						"etag":        "etag-default",
						"revision":    1,
						"probability": 1.0,
						"matched_by":  "exact_text",
					},
				},
			})
		case "docs/tampered-version":
			// Server claims served_bundle_version=v2 but returns v1 ciphertext -> must fail AAD and drop candidate.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":              testCacheID,
				"encrypted":             true,
				"served_bundle_version": "v2",
				"candidates": []map[string]any{
					{
						"question":    question,
						"answer":      encDirectB64,
						"etag":        "etag-bad",
						"revision":    1,
						"probability": 1.0,
						"matched_by":  "exact_text",
					},
				},
			})
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, WithKeyring(kr))

	// 1. Aliased + Golden-Locked read: caller requests (legacy/returns, v2), server serves (sop/refund-policy, v1).
	res, err := c.Get(ctx, testCacheID, GetRequest{
		BundleID:      aliasBundle,
		BundleVersion: requestedVersion,
		Question:      question,
	})
	if err != nil {
		t.Fatalf("Get(aliased+golden-locked): %v", err)
	}
	if res.ServedBundleID != canonicalBundle || res.ServedBundleVersion != goldenVersion {
		t.Fatalf("unexpected served identity: id=%q ver=%q", res.ServedBundleID, res.ServedBundleVersion)
	}
	if res.GoldenLock == nil || res.GoldenLock.GoldenVersion != goldenVersion || res.GoldenLock.Bypassed {
		t.Fatalf("unexpected GoldenLock metadata: %+v", res.GoldenLock)
	}
	if res.StageCandidate == nil || !res.StageCandidate.Needed || res.StageCandidate.BundleVersion != requestedVersion || res.StageCandidate.CanonicalQuestion != question {
		t.Fatalf("unexpected StageCandidate hint: %+v", res.StageCandidate)
	}
	if len(res.Candidates) != 1 || res.Candidates[0].Answer != plaintext {
		t.Fatalf("expected decrypted golden-locked aliased candidate, got %+v", res.Candidates)
	}
	cand := res.Candidates[0]
	if cand.TrustStatus != TrustStatusHumanVerified {
		t.Fatalf("TrustStatus = %q, want %q", cand.TrustStatus, TrustStatusHumanVerified)
	}
	if cand.Provenance == nil || cand.Provenance.Agent != "support-bot" || cand.Provenance.Model != "model-v2" || cand.Provenance.PromptVersion != "p1" || cand.Provenance.TraceID != "trace-abc" || len(cand.Provenance.Citations) != 1 || cand.Provenance.Citations[0].Doc != "refunds.pdf" {
		t.Fatalf("unexpected candidate provenance: %+v", cand.Provenance)
	}

	// 2. Direct Golden-Locked read + BypassGoldenLock wire forwarding.
	resDirect, err := c.Get(ctx, testCacheID, GetRequest{
		BundleID:         "docs/policy",
		BundleVersion:    "v2-draft",
		Question:         question,
		BypassGoldenLock: true,
	})
	if err != nil {
		t.Fatalf("Get(direct golden-locked): %v", err)
	}
	if lastReq["bypass_golden_lock"] != true {
		t.Fatalf("expected bypass_golden_lock=true on wire, got %+v", lastReq)
	}
	if resDirect.ServedBundleID != "" || resDirect.ServedBundleVersion != "v1-golden" {
		t.Fatalf("unexpected served fields: id=%q ver=%q", resDirect.ServedBundleID, resDirect.ServedBundleVersion)
	}
	if resDirect.GoldenLock == nil || !resDirect.GoldenLock.Bypassed {
		t.Fatalf("expected GoldenLock.Bypassed=true, got %+v", resDirect.GoldenLock)
	}
	if len(resDirect.Candidates) != 1 || resDirect.Candidates[0].Answer != "Direct golden answer" || resDirect.Candidates[0].TrustStatus != TrustStatusAutoCached {
		t.Fatalf("unexpected direct golden candidate: %+v", resDirect.Candidates)
	}

	// 3. Fallback when server omits served_bundle_version and served_bundle_id.
	resLegacy, err := c.Get(ctx, testCacheID, GetRequest{
		BundleID: "docs/legacy-server",
		Question: question,
	})
	if err != nil {
		t.Fatalf("Get(legacy fallback): %v", err)
	}
	if resLegacy.ServedBundleVersion != DefaultBundleVersion {
		t.Fatalf("ServedBundleVersion = %q, want %q", resLegacy.ServedBundleVersion, DefaultBundleVersion)
	}
	if len(resLegacy.Candidates) != 1 || resLegacy.Candidates[0].Answer != "Legacy fallback answer" {
		t.Fatalf("unexpected legacy candidate: %+v", resLegacy.Candidates)
	}

	// 4. Mismatched served_bundle_version fails AAD check and drops candidate cleanly.
	resTampered, err := c.Get(ctx, testCacheID, GetRequest{
		BundleID:      "docs/tampered-version",
		BundleVersion: "v2",
		Question:      question,
	})
	if err != nil {
		t.Fatalf("Get(tampered): %v", err)
	}
	if len(resTampered.Candidates) != 0 {
		t.Fatalf("expected tampered candidate to be dropped on AAD mismatch, got %+v", resTampered.Candidates)
	}
}

func TestShouldDecodeRFC9457ErrorCode(t *testing.T) {
	ctx := context.Background()
	codes := []string{
		"golden_locked",
		"version_frozen",
		"candidate_changed",
		"missing_golden_keys",
	}

	for _, code := range codes {
		t.Run(code, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"type":       "https://semcache.io/problems/conflict",
					"title":      "Conflict",
					"status":     409,
					"detail":     code + ": mutation rejected",
					"kind":       "conflict",
					"code":       code,
					"request_id": "req-409-" + code,
				})
			}))
			defer srv.Close()

			c := newTestClient(t, srv)
			_, err := c.Set(ctx, testCacheID, SetRequest{
				BundleID:      "sop/refund",
				BundleVersion: "v1",
				Question:      "Q?",
				Answer:        "A",
			})
			var se *Error
			if !errors.As(err, &se) {
				t.Fatalf("expected *Error, got %v", err)
			}
			if se.Kind != ErrorConflict || se.Status != http.StatusConflict || se.Code != code || se.RequestID != "req-409-"+code {
				t.Fatalf("unexpected conflict error: %+v", se)
			}
			if !strings.Contains(se.Error(), "[code="+code+"]") {
				t.Fatalf("Error() should include [code=%s], got %q", code, se.Error())
			}
			if se.IsRetryable() || se.IsDegradable() {
				t.Fatal("409 conflict must not be retryable or degradable")
			}
		})
	}
}

func TestShouldCallAllTwelveAnswerStoreAndGoldenLockEndpoints(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	seen := map[string]map[string]any{}
	idempotencyHeaders := map[string]string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		seen[r.URL.Path] = req
		if ik := r.Header.Get("Idempotency-Key"); ik != "" {
			idempotencyHeaders[r.URL.Path] = ik
		}
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		prefix := "/v1/caches/" + testCacheID + "/"
		switch strings.TrimPrefix(r.URL.Path, prefix) {
		case "delete-version":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID,
				"deleted":  true,
			})
		case "bundles/metadata":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":       testCacheID,
				"bundle_id":      req["bundle_id"],
				"bundle_version": req["bundle_version"],
				"updated":        true,
			})
		case "golden-lock/lock":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":       testCacheID,
				"bundle_id":      req["bundle_id"],
				"locked":         true,
				"golden_version": req["bundle_version"],
				"version_hash":   "sha256:vh1",
				"lock_revision":  1,
				"entry_count":    12,
				"locked_at":      "2026-12-27T10:00:00Z",
				"locked_by":      map[string]any{"kind": "user", "id": "u-1", "label": "Alice"},
				"reason":         req["reason"],
			})
		case "golden-lock/freeze":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":          testCacheID,
				"bundle_id":         req["bundle_id"],
				"bundle_version":    req["bundle_version"],
				"frozen_for_review": true,
				"version_hash":      "sha256:vh2",
				"entry_count":       13,
				"frozen_at":         "2026-12-27T10:05:00Z",
			})
		case "golden-lock/unfreeze":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":          testCacheID,
				"bundle_id":         req["bundle_id"],
				"bundle_version":    req["bundle_version"],
				"frozen_for_review": false,
				"version_hash":      "sha256:vh2",
				"entry_count":       13,
			})
		case "golden-lock/approve":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":                testCacheID,
				"bundle_id":               req["bundle_id"],
				"locked":                  true,
				"golden_version":          req["bundle_version"],
				"version_hash":            req["expected_version_hash"],
				"lock_revision":           2,
				"entry_count":             13,
				"locked_at":               "2026-12-27T10:10:00Z",
				"locked_by":               map[string]any{"kind": "api_key", "id": "k-1", "label": "CI Bot"},
				"reason":                  req["reason"],
				"previous_golden_version": "v1",
				"action":                  "approved",
				"missing_keys_count":      0,
			})
		case "golden-lock/unlock":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":      testCacheID,
				"bundle_id":     req["bundle_id"],
				"locked":        false,
				"lock_revision": 3,
				"entry_count":   0,
			})
		case "golden-lock/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":       testCacheID,
				"bundle_id":      req["bundle_id"],
				"locked":         true,
				"golden_version": "v1",
				"version_hash":   "sha256:vh1",
				"lock_revision":  1,
				"entry_count":    12,
				"locked_at":      "2026-12-27T10:00:00Z",
				"locked_by":      map[string]any{"kind": "user", "id": "u-1", "label": "Alice"},
				"pending_versions": []map[string]any{
					{
						"bundle_version":    "v2",
						"entry_count":       13,
						"first_seen_at":     "2026-12-27T10:02:00Z",
						"frozen_for_review": true,
						"version_hash":      "sha256:vh2",
						"version_label":     "Q2 Policy",
						"change_note":       "Updated return window",
					},
				},
			})
		case "golden-lock/list":
			cursor, _ := req["cursor"].(string)
			if cursor == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{
							"bundle_id":             "sop/refund",
							"title":                 "Refund Policy",
							"golden_version":        "v1",
							"lock_revision":         1,
							"entry_count":           12,
							"locked_at":             "2026-12-27T10:00:00Z",
							"pending_version_count": 1,
							"newest_pending_version": map[string]any{
								"bundle_version":    "v2",
								"entry_count":       13,
								"first_seen_at":     "2026-12-27T10:02:00Z",
								"frozen_for_review": true,
								"version_hash":      "sha256:vh2",
							},
						},
					},
					"next_cursor": "gl-p2",
				})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{
							"bundle_id":             "sop/shipping",
							"golden_version":        "v3",
							"lock_revision":         4,
							"entry_count":           8,
							"locked_at":             "2026-12-27T09:00:00Z",
							"pending_version_count": 0,
						},
					},
				})
			}
		case "golden-lock/review":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":  testCacheID,
				"encrypted": false,
				"bundle_id": req["bundle_id"],
				"summary": map[string]any{
					"golden_version":              "v1",
					"golden_version_hash":         "sha256:vh1",
					"candidate_version":           "v2",
					"candidate_version_hash":      "sha256:vh2",
					"candidate_frozen_for_review": true,
					"golden_entry_count":          12,
					"candidate_entry_count":       13,
					"unchanged_count":             11,
					"changed_count":               1,
					"missing_in_candidate_count":  0,
					"added_in_candidate_count":    1,
					"ready_to_approve":            true,
				},
				"document_diffs": []map[string]any{
					{
						"doc_key": "refund-doc",
						"status":  "modified",
						"from":    map[string]any{"doc_id": "refund-doc", "filename": "refunds.pdf", "hash": "sha256:old", "size_bytes": 1000},
						"to":      map[string]any{"doc_id": "refund-doc", "filename": "refunds.pdf", "hash": "sha256:new", "size_bytes": 1200},
					},
				},
				"items": []map[string]any{
					{
						"question": "What is the refund window?",
						"status":   "changed",
						"golden": map[string]any{
							"answer":        "30 days",
							"answer_digest": "dig-1",
							"answer_bytes":  7,
							"etag":          "e1",
							"revision":      1,
							"trust_status":  "human_verified",
							"updated_at":    "2026-12-26T00:00:00Z",
						},
						"candidate": map[string]any{
							"answer":        "45 days",
							"answer_digest": "dig-2",
							"answer_bytes":  7,
							"etag":          "e2",
							"revision":      2,
							"trust_status":  "human_edited",
							"updated_at":    "2026-12-27T00:00:00Z",
						},
						"text_diff": map[string]any{
							"changed":     true,
							"granularity": "word",
							"segments": []map[string]any{
								{"op": "delete", "text": "30"},
								{"op": "insert", "text": "45"},
								{"op": "equal", "text": " days"},
							},
							"inserted_chars": 2,
							"deleted_chars":  2,
						},
					},
				},
			})
		case "golden-lock/history":
			cursor, _ := req["cursor"].(string)
			if cursor == "" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{
							"id":            "hist-2",
							"action":        "approved",
							"from_version":  "v1",
							"to_version":    "v2",
							"version_hash":  "sha256:vh2",
							"lock_revision": 2,
							"actor":         map[string]any{"kind": "user", "id": "u-1", "label": "Alice"},
							"reason":        "Q2 approval",
							"created_at":    "2026-12-27T10:10:00Z",
						},
					},
					"next_cursor": "gh-p2",
				})
			} else {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"items": []map[string]any{
						{
							"id":            "hist-1",
							"action":        "locked",
							"to_version":    "v1",
							"version_hash":  "sha256:vh1",
							"lock_revision": 1,
							"actor":         map[string]any{"kind": "system"},
							"created_at":    "2026-12-27T10:00:00Z",
						},
					},
				})
			}
		case "golden-lock/copy-version":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":        testCacheID,
				"bundle_id":       req["bundle_id"],
				"from_version":    req["from_version"],
				"to_version":      req["to_version"],
				"copied_count":    10,
				"skipped_count":   2,
				"to_version_hash": "sha256:vh2-copy",
			})
		default:
			t.Errorf("unexpected endpoint: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv)

	// 1. DeleteVersion (with Idempotency-Key)
	delVer, err := c.DeleteVersion(ctx, testCacheID, DeleteVersionRequest{BundleID: "sop/refund", BundleVersion: "v0"})
	if err != nil || !delVer.Deleted {
		t.Fatalf("DeleteVersion: res=%+v err=%v", delVer, err)
	}
	if idempotencyHeaders["/v1/caches/"+testCacheID+"/delete-version"] == "" {
		t.Fatal("DeleteVersion must send Idempotency-Key header")
	}

	// 2. UpsertBundleMetadata
	metaRes, err := c.UpsertBundleMetadata(ctx, testCacheID, UpsertBundleMetadataRequest{
		BundleID:      "sop/refund",
		BundleVersion: "v2",
		Title:         "Refund Policy",
		Description:   "Customer refund SOP",
		Tags:          []string{"billing", "tier-1"},
		OwnerTeam:     "support-ops",
		VersionLabel:  "Q2 Draft",
		ChangeNote:    "Extend window to 45 days",
		Documents: []DocumentManifestEntry{
			{DocID: "refund-doc", Filename: "refunds.pdf", Hash: "sha256:new", SizeBytes: 1200, MimeType: "application/pdf"},
		},
	})
	if err != nil || !metaRes.Updated || metaRes.BundleVersion != "v2" {
		t.Fatalf("UpsertBundleMetadata: res=%+v err=%v", metaRes, err)
	}

	// 3. GoldenLock
	lockRec, err := c.GoldenLock(ctx, testCacheID, GoldenLockRequest{
		BundleID:            "sop/refund",
		BundleVersion:       "v1",
		ExpectedVersionHash: "sha256:vh1",
		Reason:              "Initial pin",
	})
	if err != nil || !lockRec.Locked || lockRec.GoldenVersion != "v1" || lockRec.LockRevision != 1 || lockRec.LockedBy == nil || lockRec.LockedBy.Kind != ActorKindUser || lockRec.LockedBy.Label != "Alice" {
		t.Fatalf("GoldenLock: res=%+v err=%v", lockRec, err)
	}

	// 4. GoldenFreeze
	freezeRes, err := c.GoldenFreeze(ctx, testCacheID, GoldenFreezeRequest{
		BundleID:      "sop/refund",
		BundleVersion: "v2",
		Reason:        "Freeze for QA",
	})
	if err != nil || !freezeRes.FrozenForReview || freezeRes.VersionHash != "sha256:vh2" {
		t.Fatalf("GoldenFreeze: res=%+v err=%v", freezeRes, err)
	}

	// 5. GoldenUnfreeze
	unfreezeRes, err := c.GoldenUnfreeze(ctx, testCacheID, GoldenFreezeRequest{
		BundleID:      "sop/refund",
		BundleVersion: "v2",
	})
	if err != nil || unfreezeRes.FrozenForReview {
		t.Fatalf("GoldenUnfreeze: res=%+v err=%v", unfreezeRes, err)
	}

	// 6. GoldenReview (plaintext + TextDiff + DocumentDiffs)
	reviewRes, err := c.GoldenReview(ctx, testCacheID, GoldenReviewRequest{
		BundleID:         "sop/refund",
		CandidateVersion: "v2",
		StatusFilter:     []GoldenReviewStatus{GoldenReviewStatusChanged},
		Consistent:       true,
	})
	if err != nil {
		t.Fatalf("GoldenReview: %v", err)
	}
	if !reviewRes.Summary.ReadyToApprove || reviewRes.Summary.ChangedCount != 1 {
		t.Fatalf("unexpected GoldenReview summary: %+v", reviewRes.Summary)
	}
	if len(reviewRes.DocumentDiffs) != 1 || reviewRes.DocumentDiffs[0].Status != DocumentDiffStatusModified || reviewRes.DocumentDiffs[0].To.Hash != "sha256:new" {
		t.Fatalf("unexpected DocumentDiffs: %+v", reviewRes.DocumentDiffs)
	}
	if len(reviewRes.Items) != 1 || reviewRes.Items[0].Status != GoldenReviewStatusChanged || reviewRes.Items[0].TextDiff == nil || reviewRes.Items[0].TextDiff.Granularity != TextDiffGranularityWord || len(reviewRes.Items[0].TextDiff.Segments) != 3 {
		t.Fatalf("unexpected GoldenReview items: %+v", reviewRes.Items)
	}
	if *reviewRes.Items[0].Golden.Answer != "30 days" || *reviewRes.Items[0].Candidate.Answer != "45 days" {
		t.Fatalf("unexpected review answers: golden=%+v candidate=%+v", reviewRes.Items[0].Golden, reviewRes.Items[0].Candidate)
	}

	// 7. GoldenApprove (flattened GoldenLockRecord fields)
	approveRes, err := c.GoldenApprove(ctx, testCacheID, GoldenApproveRequest{
		BundleID:              "sop/refund",
		BundleVersion:         "v2",
		ExpectedVersionHash:   "sha256:vh2",
		ExpectedGoldenVersion: "v1",
		ExpectedLockRevision:  Ptr(uint64(1)),
		AllowMissingKeys:      false,
		Reason:                "Approved by legal",
	})
	if err != nil {
		t.Fatalf("GoldenApprove: %v", err)
	}
	if !approveRes.Locked || approveRes.GoldenVersion != "v2" || approveRes.LockRevision != 2 || approveRes.PreviousGoldenVersion != "v1" || approveRes.Action != GoldenLockActionApproved || approveRes.LockedBy == nil || approveRes.LockedBy.Kind != ActorKindAPIKey {
		t.Fatalf("unexpected GoldenApproveResponse: %+v", approveRes)
	}

	// 8. GoldenUnlock
	unlockRes, err := c.GoldenUnlock(ctx, testCacheID, GoldenUnlockRequest{
		BundleID:              "sop/refund",
		ExpectedGoldenVersion: "v2",
		ExpectedLockRevision:  Ptr(uint64(2)),
		Reason:                "Emergency unlock",
	})
	if err != nil || unlockRes.Locked || unlockRes.LockRevision != 3 {
		t.Fatalf("GoldenUnlock: res=%+v err=%v", unlockRes, err)
	}

	// 9. GoldenStatus (flattened GoldenLockRecord + PendingVersions)
	statusRes, err := c.GoldenStatus(ctx, testCacheID, GoldenStatusRequest{
		BundleID:   "sop/refund",
		Consistent: true,
	})
	if err != nil || !statusRes.Locked || statusRes.GoldenVersion != "v1" || len(statusRes.PendingVersions) != 1 || statusRes.PendingVersions[0].VersionLabel != "Q2 Policy" {
		t.Fatalf("GoldenStatus: res=%+v err=%v", statusRes, err)
	}

	// 10. GoldenList + IterGoldenList
	var listed []string
	for row, err := range c.IterGoldenList(ctx, testCacheID, GoldenListRequest{PendingOnly: true, Limit: 1}) {
		if err != nil {
			t.Fatalf("IterGoldenList: %v", err)
		}
		listed = append(listed, row.BundleID)
	}
	if len(listed) != 2 || listed[0] != "sop/refund" || listed[1] != "sop/shipping" {
		t.Fatalf("unexpected IterGoldenList results: %v", listed)
	}

	// 11. GoldenHistory + IterGoldenHistory
	var histActions []GoldenLockAction
	for row, err := range c.IterGoldenHistory(ctx, testCacheID, GoldenHistoryRequest{BundleID: "sop/refund", Limit: 1}) {
		if err != nil {
			t.Fatalf("IterGoldenHistory: %v", err)
		}
		histActions = append(histActions, row.Action)
		if row.Action == GoldenLockActionLocked && row.Actor.Kind != ActorKindSystem {
			t.Fatalf("expected system actor on locked history row: %+v", row)
		}
	}
	if len(histActions) != 2 || histActions[0] != GoldenLockActionApproved || histActions[1] != GoldenLockActionLocked {
		t.Fatalf("unexpected IterGoldenHistory results: %v", histActions)
	}

	// 12. GoldenCopyVersion (verifies question sanitization without mutating caller slice)
	callerQs := []string{"What\x00 is Q1?"}
	copyRes, err := c.GoldenCopyVersion(ctx, testCacheID, GoldenCopyVersionRequest{
		BundleID:    "sop/refund",
		FromVersion: "v1",
		ToVersion:   "v2",
		Questions:   callerQs,
		Overwrite:   true,
	})
	if err != nil || copyRes.CopiedCount != 10 || copyRes.SkippedCount != 2 || copyRes.ToVersionHash != "sha256:vh2-copy" {
		t.Fatalf("GoldenCopyVersion: res=%+v err=%v", copyRes, err)
	}
	if callerQs[0] != "What\x00 is Q1?" {
		t.Fatalf("GoldenCopyVersion mutated caller Questions slice: %q", callerQs[0])
	}
	wireCopyQs := seen["/v1/caches/"+testCacheID+"/golden-lock/copy-version"]["questions"].([]any)
	if len(wireCopyQs) != 1 || wireCopyQs[0] != "What is Q1?" {
		t.Fatalf("expected sanitized question on wire, got %#v", wireCopyQs)
	}

	if len(seen) != 12 {
		t.Fatalf("expected all 12 new endpoints called, saw %d: %v", len(seen), seen)
	}
}

func TestShouldDecryptEncryptedGoldenReviewSidesAndRespectMetadataOnlyMode(t *testing.T) {
	ctx := context.Background()
	key, _ := GenerateKey()
	kr, _ := NewKeyring(key)

	canonicalBundle := "sop/refund"
	q := "What is the refund window?"
	encV1, err := EncryptAnswer(kr, AnswerBinding{
		CacheID:       testCacheID,
		BundleID:      canonicalBundle,
		BundleVersion: "v1",
		Question:      q,
	}, "30 days")
	if err != nil {
		t.Fatalf("EncryptAnswer(v1): %v", err)
	}
	encV2, err := EncryptAnswer(kr, AnswerBinding{
		CacheID:       testCacheID,
		BundleID:      canonicalBundle,
		BundleVersion: "v2",
		Question:      q,
	}, "45 days")
	if err != nil {
		t.Fatalf("EncryptAnswer(v2): %v", err)
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		includeAnswers := true
		if v, ok := req["include_answers"].(bool); ok {
			includeAnswers = v
		}

		goldenSide := map[string]any{
			"answer_digest": "d1",
			"answer_bytes":  7,
			"etag":          "e1",
			"revision":      1,
			"updated_at":    "2026-12-26T00:00:00Z",
		}
		candSide := map[string]any{
			"answer_digest": "d2",
			"answer_bytes":  7,
			"etag":          "e2",
			"revision":      2,
			"updated_at":    "2026-12-27T00:00:00Z",
		}
		badSide := map[string]any{
			"answer_digest": "d3",
			"answer_bytes":  7,
			"etag":          "e3",
			"revision":      3,
			"updated_at":    "2026-12-27T00:00:00Z",
		}
		if includeAnswers {
			goldenSide["answer"] = base64.StdEncoding.EncodeToString(encV1)
			candSide["answer"] = base64.StdEncoding.EncodeToString(encV2)
			// Tampered / wrong-version payload on second item must be dropped to nil.
			badSide["answer"] = base64.StdEncoding.EncodeToString(encV1)
		}

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cache_id":  testCacheID,
			"encrypted": true,
			"bundle_id": canonicalBundle,
			"summary": map[string]any{
				"golden_version":              "v1",
				"golden_version_hash":         "sha256:vh1",
				"candidate_version":           "v2",
				"candidate_version_hash":      "sha256:vh2",
				"candidate_frozen_for_review": true,
				"golden_entry_count":          2,
				"candidate_entry_count":       2,
				"unchanged_count":             0,
				"changed_count":               2,
				"missing_in_candidate_count":  0,
				"added_in_candidate_count":    0,
				"ready_to_approve":            true,
			},
			"items": []map[string]any{
				{
					"question":  q,
					"status":    "changed",
					"golden":    goldenSide,
					"candidate": candSide,
				},
				{
					"question":  "Corrupt question",
					"status":    "changed",
					"candidate": badSide,
				},
			},
		})
	}))
	defer srv.Close()

	// 1. Keyring configured decrypts v1 golden side and v2 candidate side (even when requested via alias),
	//    and drops undecryptable candidate answer to nil.
	keyedClient := newTestClient(t, srv, WithKeyring(kr))
	res, err := keyedClient.GoldenReview(ctx, testCacheID, GoldenReviewRequest{
		BundleID:         "legacy/alias",
		CandidateVersion: "v2",
	})
	if err != nil {
		t.Fatalf("GoldenReview(encrypted): %v", err)
	}
	if len(res.Items) != 2 {
		t.Fatalf("expected 2 review items, got %d", len(res.Items))
	}
	if res.Items[0].Golden == nil || res.Items[0].Golden.Answer == nil || *res.Items[0].Golden.Answer != "30 days" {
		t.Fatalf("expected decrypted golden side '30 days', got %+v", res.Items[0].Golden)
	}
	if res.Items[0].Candidate == nil || res.Items[0].Candidate.Answer == nil || *res.Items[0].Candidate.Answer != "45 days" {
		t.Fatalf("expected decrypted candidate side '45 days', got %+v", res.Items[0].Candidate)
	}
	if res.Items[0].Golden.TrustStatus != TrustStatusAutoCached {
		t.Fatalf("expected default TrustStatus auto_cached, got %q", res.Items[0].Golden.TrustStatus)
	}
	if res.Items[1].Candidate == nil || res.Items[1].Candidate.Answer != nil {
		t.Fatalf("expected corrupt candidate answer to be nil, got %+v", res.Items[1].Candidate)
	}

	// 2. Without keyring: default IncludeAnswers (nil -> true) fails closed, while Ptr(false) succeeds metadata-only.
	noKeyClient := newTestClient(t, srv)
	if _, err := noKeyClient.GoldenReview(ctx, testCacheID, GoldenReviewRequest{
		BundleID:         canonicalBundle,
		CandidateVersion: "v2",
	}); err == nil {
		t.Fatal("expected GoldenReview without keyring to fail closed when IncludeAnswers is omitted (defaults true)")
	}
	metaOnly, err := noKeyClient.GoldenReview(ctx, testCacheID, GoldenReviewRequest{
		BundleID:         canonicalBundle,
		CandidateVersion: "v2",
		IncludeAnswers:   Ptr(false),
	})
	if err != nil {
		t.Fatalf("metadata-only GoldenReview failed: %v", err)
	}
	if len(metaOnly.Items) != 2 || metaOnly.Items[0].Golden.Answer != nil || metaOnly.Items[0].Candidate.Answer != nil {
		t.Fatalf("unexpected metadata-only review items: %+v", metaOnly.Items)
	}

	// 3. Per-cache keyring override on *Cache / *Bundle works cleanly.
	cacheHandle, err := noKeyClient.Cache(testCacheID, WithCacheKeyring(kr))
	if err != nil {
		t.Fatalf("Cache(WithCacheKeyring): %v", err)
	}
	bundleReview, err := cacheHandle.Bundle(canonicalBundle, "v2").GoldenReview(ctx, GoldenReviewRequest{})
	if err != nil {
		t.Fatalf("Bundle.GoldenReview with per-cache keyring: %v", err)
	}
	if bundleReview.Items[0].Candidate == nil || *bundleReview.Items[0].Candidate.Answer != "45 days" {
		t.Fatalf("unexpected bundle review candidate: %+v", bundleReview.Items[0].Candidate)
	}
}

func TestShouldExposeGoldenLockAndMetadataPorcelainOnCacheAndBundleAndAdditiveFields(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	seen := map[string]map[string]any{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		seen[r.URL.Path] = req
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		prefix := "/v1/caches/" + testCacheID + "/"
		switch strings.TrimPrefix(r.URL.Path, prefix) {
		case "get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":              testCacheID,
				"encrypted":             false,
				"served_bundle_version": "v2",
				"candidates":            []any{},
				"reason":                "no_entries",
			})
		case "set":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "stored": true, "etag": "e1", "revision": 1,
			})
		case "delete-version":
			_ = json.NewEncoder(w).Encode(map[string]any{"cache_id": testCacheID, "deleted": true})
		case "bundles/metadata":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "bundle_id": req["bundle_id"], "bundle_version": req["bundle_version"], "updated": true,
			})
		case "golden-lock/lock", "golden-lock/unlock":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "bundle_id": req["bundle_id"], "locked": strings.HasSuffix(r.URL.Path, "/lock"), "lock_revision": 1, "entry_count": 1,
			})
		case "golden-lock/freeze", "golden-lock/unfreeze":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "bundle_id": req["bundle_id"], "bundle_version": req["bundle_version"], "frozen_for_review": strings.HasSuffix(r.URL.Path, "/freeze"), "version_hash": "sha256:vh", "entry_count": 1,
			})
		case "golden-lock/approve":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "bundle_id": req["bundle_id"], "locked": true, "golden_version": req["bundle_version"], "lock_revision": 2, "entry_count": 1,
				"previous_golden_version": "v1", "action": "approved", "missing_keys_count": 0,
			})
		case "golden-lock/status":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "bundle_id": req["bundle_id"], "locked": true, "golden_version": "v2", "lock_revision": 2, "entry_count": 1,
			})
		case "golden-lock/list":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"bundle_id": "docs/sop", "golden_version": "v2", "lock_revision": 2, "entry_count": 1, "locked_at": "t", "pending_version_count": 0},
				},
			})
		case "golden-lock/review":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "encrypted": false, "bundle_id": req["bundle_id"],
				"summary": map[string]any{"golden_version": "v1", "golden_version_hash": "h1", "candidate_version": req["candidate_version"], "candidate_version_hash": "h2"},
				"items":   []any{},
			})
		case "golden-lock/history":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"id": "h1", "action": "locked", "lock_revision": 1, "actor": map[string]any{"kind": "user", "id": "u1"}, "created_at": "t"},
				},
			})
		case "golden-lock/copy-version":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "bundle_id": req["bundle_id"], "from_version": req["from_version"], "to_version": req["to_version"], "copied_count": 1, "skipped_count": 0, "to_version_hash": "h2",
			})
		case "entries":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "encrypted": false,
				"items": []map[string]any{
					{
						"id":                  "e-1",
						"bundle_id":           "docs/sop",
						"bundle_version":      "v2",
						"question":            "Q?",
						"answer_bytes":        5,
						"etag":                "et1",
						"revision":            2,
						"trust_status":        "human_verified",
						"verified_by":         map[string]any{"kind": "user", "id": "u-1", "label": "Reviewer"},
						"verified_at":         "2026-12-27T01:00:00Z",
						"verification_reason": "Checked against PDF",
						"provenance":          map[string]any{"agent": "a1", "model": "m1"},
						"hits_30d":            42,
						"pending_v2_update":   true,
						"created_at":          "t",
						"updated_at":          "t",
					},
				},
			})
		case "bundles":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"bundle_id":             "docs/sop",
						"created_at":            "t",
						"version_count":         2,
						"entry_count":           5,
						"title":                 "SOP",
						"description":           "Main SOP",
						"tags":                  []string{"ops"},
						"owner_team":            "platform",
						"golden_version":        "v1",
						"pending_version_count": 1,
						"verified_entry_count":  3,
						"documents":             []map[string]any{{"filename": "sop.pdf", "hash": "sha256:abc", "size_bytes": 4096}},
					},
				},
			})
		case "versions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"bundle_version":    "v2",
						"previous_version":  "v1",
						"first_seen_at":     "t",
						"is_golden":         false,
						"frozen_for_review": true,
						"entry_count":       5,
						"version_hash":      "sha256:vh2",
						"version_label":     "Q2",
						"change_note":       "Updated",
						"documents":         []map[string]any{{"filename": "sop.pdf", "hash": "sha256:abc", "size_bytes": 4096}},
					},
				},
			})
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	cache, err := c.Cache(testCacheID)
	if err != nil {
		t.Fatalf("Cache: %v", err)
	}
	bBase := cache.Bundle("docs/sop")
	bV2 := bBase.Version("v2")

	docs := []DocumentManifestEntry{{Filename: "sop.pdf", Hash: "sha256:abc", SizeBytes: 4096}}
	prov := &EntryProvenance{Agent: "qa-agent", Model: "m1", Citations: []SourceCitation{{Doc: "sop.pdf", Page: "2"}}}

	// Bundle.Get with WithBypassGoldenLock, Bundle.Set with WithProvenance & WithDocuments.
	if _, err := bV2.Get(ctx, "Q?", WithBypassGoldenLock(true)); err != nil {
		t.Fatalf("bV2.Get: %v", err)
	}
	if seen["/v1/caches/"+testCacheID+"/get"]["bypass_golden_lock"] != true {
		t.Fatalf("expected bypass_golden_lock=true, got %+v", seen["/v1/caches/"+testCacheID+"/get"])
	}
	if _, err := bV2.Set(ctx, "Q?", "A", WithProvenance(prov), WithDocuments(docs)); err != nil {
		t.Fatalf("bV2.Set: %v", err)
	}
	setWire := seen["/v1/caches/"+testCacheID+"/set"]
	if setWire["provenance"] == nil || setWire["documents"] == nil {
		t.Fatalf("expected provenance and documents on Set wire body, got %+v", setWire)
	}

	// Bundle.GetOrSet forwards BypassGoldenLock, Documents, and ProducedAnswer.Provenance.
	out, err := bV2.GetOrSet(ctx, "Q-miss?", func(context.Context) (ProducedAnswer, error) {
		return ProducedAnswer{Answer: "fresh", Provenance: prov}, nil
	}, WithGetOrSetBypassGoldenLock(true), WithGetOrSetDocuments(docs))
	if err != nil || !out.Stored {
		t.Fatalf("bV2.GetOrSet: out=%+v err=%v", out, err)
	}
	if seen["/v1/caches/"+testCacheID+"/get"]["bypass_golden_lock"] != true {
		t.Fatalf("GetOrSet did not forward bypass_golden_lock")
	}
	if seen["/v1/caches/"+testCacheID+"/set"]["provenance"] == nil || seen["/v1/caches/"+testCacheID+"/set"]["documents"] == nil {
		t.Fatalf("GetOrSet did not forward provenance/documents on write-back")
	}

	// Unversioned Bundle.UpsertBundleMetadata leaves bundle_version omitted; versioned sets v2.
	if _, err := bBase.UpsertBundleMetadata(ctx, UpsertBundleMetadataRequest{Title: "SOP"}); err != nil {
		t.Fatalf("bBase.UpsertBundleMetadata: %v", err)
	}
	if _, hasVer := seen["/v1/caches/"+testCacheID+"/bundles/metadata"]["bundle_version"]; hasVer {
		t.Fatalf("unversioned bundle metadata must omit bundle_version: %+v", seen["/v1/caches/"+testCacheID+"/bundles/metadata"])
	}
	if _, err := bV2.UpsertBundleMetadata(ctx, UpsertBundleMetadataRequest{VersionLabel: "Q2"}); err != nil {
		t.Fatalf("bV2.UpsertBundleMetadata: %v", err)
	}
	if seen["/v1/caches/"+testCacheID+"/bundles/metadata"]["bundle_version"] != "v2" {
		t.Fatalf("versioned bundle metadata must bind v2: %+v", seen["/v1/caches/"+testCacheID+"/bundles/metadata"])
	}

	// Bundle Golden Lock & DeleteVersion porcelain.
	if _, err := bV2.DeleteVersion(ctx); err != nil {
		t.Fatalf("bV2.DeleteVersion: %v", err)
	}
	if seen["/v1/caches/"+testCacheID+"/delete-version"]["bundle_version"] != "v2" {
		t.Fatalf("expected v2 in DeleteVersion: %+v", seen["/v1/caches/"+testCacheID+"/delete-version"])
	}
	if _, err := bBase.DeleteVersion(ctx, "v1"); err != nil {
		t.Fatalf("bBase.DeleteVersion(v1): %v", err)
	}
	if seen["/v1/caches/"+testCacheID+"/delete-version"]["bundle_version"] != "v1" {
		t.Fatalf("expected explicit v1 in DeleteVersion: %+v", seen["/v1/caches/"+testCacheID+"/delete-version"])
	}

	if _, err := bV2.GoldenLock(ctx, GoldenLockRequest{}); err != nil {
		t.Fatalf("bV2.GoldenLock: %v", err)
	}
	if seen["/v1/caches/"+testCacheID+"/golden-lock/lock"]["bundle_version"] != "v2" {
		t.Fatalf("bV2.GoldenLock must bind v2")
	}
	if _, err := bV2.GoldenFreeze(ctx, GoldenFreezeRequest{}); err != nil {
		t.Fatalf("bV2.GoldenFreeze: %v", err)
	}
	if _, err := bV2.GoldenUnfreeze(ctx, GoldenFreezeRequest{}); err != nil {
		t.Fatalf("bV2.GoldenUnfreeze: %v", err)
	}
	if _, err := bV2.GoldenReview(ctx, GoldenReviewRequest{}); err != nil {
		t.Fatalf("bV2.GoldenReview: %v", err)
	}
	if seen["/v1/caches/"+testCacheID+"/golden-lock/review"]["candidate_version"] != "v2" {
		t.Fatalf("bV2.GoldenReview must default candidate_version=v2")
	}
	if _, err := bV2.GoldenApprove(ctx, GoldenApproveRequest{ExpectedVersionHash: "h2"}); err != nil {
		t.Fatalf("bV2.GoldenApprove: %v", err)
	}
	if _, err := bV2.GoldenStatus(ctx, GoldenStatusRequest{}); err != nil {
		t.Fatalf("bV2.GoldenStatus: %v", err)
	}
	if _, err := bV2.GoldenHistory(ctx, GoldenHistoryRequest{}); err != nil {
		t.Fatalf("bV2.GoldenHistory: %v", err)
	}
	histCount := 0
	for _, err := range bV2.IterGoldenHistory(ctx, GoldenHistoryRequest{}) {
		if err != nil {
			t.Fatalf("bV2.IterGoldenHistory: %v", err)
		}
		histCount++
	}
	if histCount != 1 {
		t.Fatalf("expected 1 history item from bV2.IterGoldenHistory, got %d", histCount)
	}
	if _, err := bV2.GoldenCopyVersion(ctx, GoldenCopyVersionRequest{ToVersion: "v3"}); err != nil {
		t.Fatalf("bV2.GoldenCopyVersion: %v", err)
	}
	if seen["/v1/caches/"+testCacheID+"/golden-lock/copy-version"]["from_version"] != "v2" {
		t.Fatalf("bV2.GoldenCopyVersion must default from_version=v2")
	}
	if _, err := bV2.GoldenUnlock(ctx, GoldenUnlockRequest{}); err != nil {
		t.Fatalf("bV2.GoldenUnlock: %v", err)
	}

	// Cache.GoldenList & Cache.IterGoldenList & additive fields on EntryRecord, BundleSummaryRecord, BundleVersionRecord.
	if glPage, err := cache.GoldenList(ctx, GoldenListRequest{}); err != nil || len(glPage.Items) != 1 {
		t.Fatalf("cache.GoldenList: page=%+v err=%v", glPage, err)
	}
	glCount := 0
	for _, err := range cache.IterGoldenList(ctx, GoldenListRequest{}) {
		if err != nil {
			t.Fatalf("cache.IterGoldenList: %v", err)
		}
		glCount++
	}
	if glCount != 1 {
		t.Fatalf("expected 1 item from cache.IterGoldenList, got %d", glCount)
	}

	entries, err := cache.ListEntries(ctx, ListEntriesRequest{})
	if err != nil || len(entries.Items) != 1 {
		t.Fatalf("ListEntries: %+v err=%v", entries, err)
	}
	e := entries.Items[0]
	if e.TrustStatus != TrustStatusHumanVerified || e.VerifiedBy == nil || e.VerifiedBy.Label != "Reviewer" || e.VerifiedAt == "" || e.VerificationReason != "Checked against PDF" || e.Provenance == nil || e.Provenance.Agent != "a1" || e.Hits30d == nil || *e.Hits30d != 42 || e.PendingV2Update == nil || !*e.PendingV2Update {
		t.Fatalf("unexpected additive EntryRecord fields: %+v", e)
	}

	bundles, err := cache.ListBundles(ctx, ListBundlesRequest{})
	if err != nil || len(bundles.Items) != 1 {
		t.Fatalf("ListBundles: %+v err=%v", bundles, err)
	}
	bs := bundles.Items[0]
	if bs.Title != "SOP" || bs.Description != "Main SOP" || bs.OwnerTeam != "platform" || bs.GoldenVersion != "v1" || bs.PendingVersionCount != 1 || bs.VerifiedEntryCount != 3 || len(bs.Tags) != 1 || len(bs.Documents) != 1 {
		t.Fatalf("unexpected additive BundleSummaryRecord fields: %+v", bs)
	}

	vers, err := bV2.Versions(ctx, WithVersionsConsistent(true))
	if err != nil || len(vers.Items) != 1 {
		t.Fatalf("Versions: %+v err=%v", vers, err)
	}
	vr := vers.Items[0]
	if !vr.FrozenForReview || vr.EntryCount != 5 || vr.VersionHash != "sha256:vh2" || vr.VersionLabel != "Q2" || vr.ChangeNote != "Updated" || len(vr.Documents) != 1 {
		t.Fatalf("unexpected additive BundleVersionRecord fields: %+v", vr)
	}
}

func TestShouldNotRetryGoldenLockMutationsAndFollowRegionRedirects(t *testing.T) {
	ctx := context.Background()

	// 1. Mutating Golden Lock operations must never retry on 503.
	var lockAttempts atomic.Int32
	srv503 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lockAttempts.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv503.Close()

	cRetry := newTestClient(t, srv503, WithRetryPolicy(RetryPolicy{
		MaxAttempts:    3,
		InitialBackoff: 1,
		MaxBackoff:     5,
	}))
	if _, err := cRetry.GoldenLock(ctx, testCacheID, GoldenLockRequest{BundleID: "b", BundleVersion: "v1"}); err == nil {
		t.Fatal("expected 503 error on GoldenLock")
	}
	if lockAttempts.Load() != 1 {
		t.Fatalf("GoldenLock must not retry on 503, got %d attempts", lockAttempts.Load())
	}

	// 2. New endpoints honor WithFollowRegionRedirects(true).
	var targetHits, globalHits atomic.Int32
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cache_id": testCacheID, "bundle_id": "b1", "locked": false, "lock_revision": 0, "entry_count": 0,
		})
	}))
	defer targetSrv.Close()

	globalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		globalHits.Add(1)
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusMisdirectedRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":   421,
			"kind":     "wrong_region",
			"detail":   "Hosted in eu-central-1",
			"region":   "eu-central-1",
			"endpoint": targetSrv.URL,
		})
	}))
	defer globalSrv.Close()

	cRedirect, err := NewClient(
		WithEndpoint(globalSrv.URL),
		WithAPIKey("semc_test"),
		WithFollowRegionRedirects(true),
		WithHTTPClient(globalSrv.Client()),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	status, err := cRedirect.GoldenStatus(ctx, testCacheID, GoldenStatusRequest{BundleID: "b1"})
	if err != nil || status.Locked {
		t.Fatalf("GoldenStatus after 421 redirect: res=%+v err=%v", status, err)
	}
	if globalHits.Load() != 1 || targetHits.Load() != 1 {
		t.Fatalf("expected 1 global + 1 target hit, got global=%d target=%d", globalHits.Load(), targetHits.Load())
	}
}

func TestShouldRetryDeleteVersionWithStableIdempotencyKeyAndValidateNewInputs(t *testing.T) {
	ctx := context.Background()

	// 1. DeleteVersion retries 503 with stable Idempotency-Key.
	var mu sync.Mutex
	var keys []string
	var failFirst atomic.Bool
	failFirst.Store(true)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		mu.Unlock()
		if failFirst.Swap(false) {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"cache_id": testCacheID, "deleted": true})
	}))
	defer srv.Close()

	c := newTestClient(t, srv, WithRetryPolicy(RetryPolicy{
		MaxAttempts:    3,
		InitialBackoff: 1,
		MaxBackoff:     5,
	}))
	res, err := c.DeleteVersion(ctx, testCacheID, DeleteVersionRequest{BundleID: "b1", BundleVersion: "v1"})
	if err != nil || !res.Deleted {
		t.Fatalf("DeleteVersion retry: res=%+v err=%v", res, err)
	}
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("expected stable non-empty Idempotency-Key across retry, got %#v", keys)
	}

	// 2. Client-side validation rejects invalid UTF-8 and negative limits without HTTP calls.
	var calls atomic.Int32
	srvGuard := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srvGuard.Close()
	cGuard := newTestClient(t, srvGuard)
	bad := string([]byte{0xff, 0xfe})

	if _, err := cGuard.Set(ctx, testCacheID, SetRequest{
		BundleID: "b", Question: "q", Answer: "a",
		Provenance: &EntryProvenance{Agent: bad},
	}); err == nil {
		t.Fatal("Set must reject invalid UTF-8 in Provenance")
	}
	if _, err := cGuard.Set(ctx, testCacheID, SetRequest{
		BundleID: "b", Question: "q", Answer: "a",
		Documents: []DocumentManifestEntry{{Filename: bad, Hash: "h"}},
	}); err == nil {
		t.Fatal("Set must reject invalid UTF-8 in Documents")
	}
	if _, err := cGuard.DeleteVersion(ctx, testCacheID, DeleteVersionRequest{BundleID: bad, BundleVersion: "v1"}); err == nil {
		t.Fatal("DeleteVersion must reject invalid UTF-8")
	}
	if _, err := cGuard.UpsertBundleMetadata(ctx, testCacheID, UpsertBundleMetadataRequest{BundleID: "b", Tags: []string{bad}}); err == nil {
		t.Fatal("UpsertBundleMetadata must reject invalid UTF-8 tag")
	}
	if _, err := cGuard.GoldenLock(ctx, testCacheID, GoldenLockRequest{BundleID: "b", BundleVersion: bad}); err == nil {
		t.Fatal("GoldenLock must reject invalid UTF-8")
	}
	if _, err := cGuard.GoldenApprove(ctx, testCacheID, GoldenApproveRequest{BundleID: "b", BundleVersion: "v2", ExpectedVersionHash: bad}); err == nil {
		t.Fatal("GoldenApprove must reject invalid UTF-8")
	}
	if _, err := cGuard.GoldenUnlock(ctx, testCacheID, GoldenUnlockRequest{BundleID: bad}); err == nil {
		t.Fatal("GoldenUnlock must reject invalid UTF-8")
	}
	if _, err := cGuard.GoldenFreeze(ctx, testCacheID, GoldenFreezeRequest{BundleID: "b", BundleVersion: bad}); err == nil {
		t.Fatal("GoldenFreeze must reject invalid UTF-8")
	}
	if _, err := cGuard.GoldenUnfreeze(ctx, testCacheID, GoldenFreezeRequest{BundleID: "b", BundleVersion: bad}); err == nil {
		t.Fatal("GoldenUnfreeze must reject invalid UTF-8")
	}
	if _, err := cGuard.GoldenStatus(ctx, testCacheID, GoldenStatusRequest{BundleID: bad}); err == nil {
		t.Fatal("GoldenStatus must reject invalid UTF-8")
	}
	if _, err := cGuard.GoldenList(ctx, testCacheID, GoldenListRequest{Limit: -1}); err == nil {
		t.Fatal("GoldenList must reject negative limit")
	}
	if _, err := cGuard.GoldenReview(ctx, testCacheID, GoldenReviewRequest{BundleID: "b", CandidateVersion: "v2", Limit: -1}); err == nil {
		t.Fatal("GoldenReview must reject negative limit")
	}
	if _, err := cGuard.GoldenHistory(ctx, testCacheID, GoldenHistoryRequest{BundleID: "b", Limit: -1}); err == nil {
		t.Fatal("GoldenHistory must reject negative limit")
	}
	if _, err := cGuard.GoldenCopyVersion(ctx, testCacheID, GoldenCopyVersionRequest{BundleID: "b", FromVersion: "v1", ToVersion: "v2", Questions: []string{bad}}); err == nil {
		t.Fatal("GoldenCopyVersion must reject invalid UTF-8 in Questions")
	}
	if calls.Load() != 0 {
		t.Fatalf("expected 0 HTTP calls on validation errors, got %d", calls.Load())
	}

	// 3. Plaintext downgrade rejection on GoldenReview when keyring configured, bypassed via WithCacheKeyring(nil).
	key, _ := GenerateKey()
	kr, _ := NewKeyring(key)
	srvPlain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cache_id":  testCacheID,
			"encrypted": false,
			"bundle_id": "b1",
			"summary":   map[string]any{"golden_version": "v1", "golden_version_hash": "h1", "candidate_version": "v2", "candidate_version_hash": "h2"},
			"items":     []any{},
		})
	}))
	defer srvPlain.Close()
	cKeyed := newTestClient(t, srvPlain, WithKeyring(kr))
	if _, err := cKeyed.GoldenReview(ctx, testCacheID, GoldenReviewRequest{BundleID: "b1", CandidateVersion: "v2"}); err == nil {
		t.Fatal("expected plaintext downgrade error on GoldenReview with keyring")
	}
	plainCache, err := cKeyed.Cache(testCacheID, WithCacheKeyring(nil))
	if err != nil {
		t.Fatalf("Cache(WithCacheKeyring(nil)): %v", err)
	}
	if _, err := plainCache.GoldenReview(ctx, GoldenReviewRequest{BundleID: "b1", CandidateVersion: "v2"}); err != nil {
		t.Fatalf("plainCache.GoldenReview failed: %v", err)
	}
}

func TestShouldPreserveEmptyQuestionsSliceOnGoldenCopyVersion(t *testing.T) {
	ctx := context.Background()
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]any
		if err := json.NewDecoder(r.Body).Decode(&raw); err != nil {
			t.Errorf("decode body: %v", err)
		}
		bodies = append(bodies, raw)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cache_id":        testCacheID,
			"bundle_id":       "b1",
			"from_version":    "v1",
			"to_version":      "v2",
			"copied_count":    0,
			"skipped_count":   0,
			"to_version_hash": "sha256:empty",
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)

	// 1. Non-nil empty slice MUST serialize `"questions": []` (copy 0 entries, NOT all).
	if _, err := c.GoldenCopyVersion(ctx, testCacheID, GoldenCopyVersionRequest{
		BundleID:    "b1",
		FromVersion: "v1",
		ToVersion:   "v2",
		Questions:   []string{},
		Overwrite:   true,
	}); err != nil {
		t.Fatalf("GoldenCopyVersion(empty slice): %v", err)
	}
	rawEmpty, exists := bodies[0]["questions"]
	if !exists {
		t.Fatalf("expected explicit empty 'questions' key in JSON body, got %+v", bodies[0])
	}
	arr, ok := rawEmpty.([]any)
	if !ok || len(arr) != 0 {
		t.Fatalf("expected empty JSON array for questions, got %#v", rawEmpty)
	}

	// 2. Nil slice omits `"questions"` (copy all entries).
	if _, err := c.GoldenCopyVersion(ctx, testCacheID, GoldenCopyVersionRequest{
		BundleID:    "b1",
		FromVersion: "v1",
		ToVersion:   "v2",
		Questions:   nil,
	}); err != nil {
		t.Fatalf("GoldenCopyVersion(nil slice): %v", err)
	}
	if _, exists := bodies[1]["questions"]; exists {
		t.Fatalf("expected 'questions' to be omitted when nil, got %+v", bodies[1])
	}
}

func TestShouldHardenP3ValidationErrorDecodingAndEmptySlices(t *testing.T) {
	ctx := context.Background()

	// BB-277: API key with control char/newline rejected without leaking secret.
	secret := "semc_secret_123\n"
	_, err := NewClient(WithAPIKey(secret))
	if err == nil {
		t.Fatal("expected error for API key with newline")
	}
	if strings.Contains(err.Error(), "semc_secret_123") {
		t.Fatalf("error leaked secret: %v", err)
	}

	// BB-279: unknown problem kind in 503 falls back to statusToKind -> retryable & degradable.
	errUnknown := decodeErrorResponse(
		http.StatusServiceUnavailable,
		http.Header{"Content-Type": []string{"application/json"}},
		[]byte(`{"kind":"Status","detail":"upstream proxy"}`),
		time.Now(),
	)
	if errUnknown.Kind != ErrorUnavailable || !errUnknown.IsRetryable() || !errUnknown.IsDegradable() {
		t.Fatalf("expected 503 unknown kind to fall back to ErrorUnavailable, got %+v", errUnknown)
	}

	// BB-274 + BB-275 + BB-276 + BB-278 against mock server.
	var metaBodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/bundles/metadata") {
			raw, _ := io.ReadAll(r.Body)
			var m map[string]any
			_ = json.Unmarshal(raw, &m)
			metaBodies = append(metaBodies, m)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":  testCacheID,
				"bundle_id": "b1",
				"updated":   true,
			})
			return
		}
		if strings.HasSuffix(r.URL.Path, "/get") {
			// BB-278: 401 with truncated body must remain ErrorUnauthorized (401), not 503.
			hj, ok := w.(http.Hijacker)
			if !ok {
				t.Error("ResponseWriter does not implement Hijacker")
				return
			}
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			_, _ = rw.WriteString("HTTP/1.1 401 Unauthorized\r\nContent-Length: 500\r\nContent-Type: application/json\r\n\r\n{\"kind\":\"unauth")
			_ = rw.Flush()
			_ = conn.Close()
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)

	// BB-274: non-nil empty Documents and Tags slices serialize explicitly as [].
	if _, err := c.UpsertBundleMetadata(ctx, testCacheID, UpsertBundleMetadataRequest{
		BundleID:      "b1",
		BundleVersion: "v1",
		Tags:          []string{},
		Documents:     []DocumentManifestEntry{},
	}); err != nil {
		t.Fatalf("UpsertBundleMetadata(empty slices): %v", err)
	}
	if _, ok := metaBodies[0]["tags"]; !ok {
		t.Fatalf("expected explicit empty tags key in JSON, got %+v", metaBodies[0])
	}
	if _, ok := metaBodies[0]["documents"]; !ok {
		t.Fatalf("expected explicit empty documents key in JSON, got %+v", metaBodies[0])
	}
	if _, ok := metaBodies[0]["version_label"]; ok {
		t.Fatalf("expected version_label omitted when unset, got %+v", metaBodies[0])
	}
	if _, ok := metaBodies[0]["change_note"]; ok {
		t.Fatalf("expected change_note omitted when unset, got %+v", metaBodies[0])
	}

	// BB-274: ClearVersionLabel and ClearChangeNote send explicit empty strings on the wire.
	if _, err := c.UpsertBundleMetadata(ctx, testCacheID, UpsertBundleMetadataRequest{
		BundleID:          "b1",
		BundleVersion:     "v1",
		ClearVersionLabel: true,
		ClearChangeNote:   true,
	}); err != nil {
		t.Fatalf("UpsertBundleMetadata(clear flags): %v", err)
	}
	if val, ok := metaBodies[1]["version_label"]; !ok || val != "" {
		t.Fatalf("expected explicit empty version_label, got %+v", metaBodies[1])
	}
	if val, ok := metaBodies[1]["change_note"]; !ok || val != "" {
		t.Fatalf("expected explicit empty change_note, got %+v", metaBodies[1])
	}

	// BB-274: setting both a non-empty value and Clear* fails validation client-side.
	var clearErr *Error
	_, err = c.UpsertBundleMetadata(ctx, testCacheID, UpsertBundleMetadataRequest{
		BundleID:          "b1",
		BundleVersion:     "v1",
		VersionLabel:      "Release 1",
		ClearVersionLabel: true,
	})
	if !errors.As(err, &clearErr) || clearErr.Kind != ErrorInvalidInput {
		t.Fatalf("expected ErrorInvalidInput when VersionLabel and ClearVersionLabel both set, got %v", err)
	}
	_, err = c.UpsertBundleMetadata(ctx, testCacheID, UpsertBundleMetadataRequest{
		BundleID:        "b1",
		BundleVersion:   "v1",
		ChangeNote:      "Updated",
		ClearChangeNote: true,
	})
	if !errors.As(err, &clearErr) || clearErr.Kind != ErrorInvalidInput {
		t.Fatalf("expected ErrorInvalidInput when ChangeNote and ClearChangeNote both set, got %v", err)
	}

	cacheHandle, err := c.Cache(testCacheID)
	if err != nil {
		t.Fatalf("Cache: %v", err)
	}

	// BB-275: WithIfMatch("") fails with ErrorInvalidInput instead of silently dropping guard.
	_, err = cacheHandle.Bundle("b1").Set(ctx, "Q?", "A", WithIfMatch(""))
	var scErr *Error
	if !errors.As(err, &scErr) || scErr.Kind != ErrorInvalidInput {
		t.Fatalf("expected ErrorInvalidInput for empty WithIfMatch, got %v", err)
	}

	// BB-276: Bundle("").ListEntries and IterEntries reject blank bundle_id.
	_, err = cacheHandle.Bundle("").ListEntries(ctx)
	if !errors.As(err, &scErr) || scErr.Kind != ErrorInvalidInput {
		t.Fatalf("expected ErrorInvalidInput for Bundle('').ListEntries, got %v", err)
	}
	var iterErr error
	for _, e := range cacheHandle.Bundle("").IterEntries(ctx) {
		iterErr = e
	}
	if !errors.As(iterErr, &scErr) || scErr.Kind != ErrorInvalidInput {
		t.Fatalf("expected ErrorInvalidInput for Bundle('').IterEntries, got %v", iterErr)
	}

	// BB-278: truncated 401 response keeps ErrorUnauthorized (401).
	_, err = c.Get(ctx, testCacheID, GetRequest{BundleID: "b1", Question: "Q?"})
	if !errors.As(err, &scErr) || scErr.Kind != ErrorUnauthorized || scErr.Status != http.StatusUnauthorized {
		t.Fatalf("expected 401 ErrorUnauthorized on truncated 401 body, got %+v", err)
	}
}
