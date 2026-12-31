package semcache

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const testCacheID = "01960000-0000-7000-8000-000000000001"

func newTestClient(t *testing.T, srv *httptest.Server, extra ...ClientOption) *Client {
	t.Helper()
	opts := []ClientOption{
		WithEndpoint(srv.URL),
		WithAPIKey("sk_test_123"),
		WithHTTPClient(srv.Client()),
		WithRetryPolicy(RetryPolicy{MaxAttempts: 1}),
	}
	opts = append(opts, extra...)
	c, err := NewClient(opts...)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	return c
}

func TestShouldValidateClientOptions(t *testing.T) {
	c, err := NewClient()
	if err != nil {
		t.Fatalf("NewClient default: %v", err)
	}
	if c.Endpoint() != DefaultEndpoint {
		t.Fatalf("default endpoint = %q, want %q", c.Endpoint(), DefaultEndpoint)
	}

	cReg, err := NewClient(WithRegion("eu-central-1"))
	if err != nil {
		t.Fatalf("NewClient WithRegion: %v", err)
	}
	if cReg.Endpoint() != "https://eu-central-1.api.semcache.io" {
		t.Fatalf("regional endpoint = %q", cReg.Endpoint())
	}

	cTwoChar, err := NewClient(WithRegion("us"))
	if err != nil {
		t.Fatalf("NewClient WithRegion(us): %v", err)
	}
	if cTwoChar.Endpoint() != "https://us.api.semcache.io" {
		t.Fatalf("2-char regional endpoint = %q", cTwoChar.Endpoint())
	}

	cTrim, err := NewClient(WithEndpoint("https://custom.example.com///"))
	if err != nil {
		t.Fatalf("NewClient WithEndpoint trailing slash: %v", err)
	}
	if cTrim.Endpoint() != "https://custom.example.com" {
		t.Fatalf("trimmed endpoint = %q", cTrim.Endpoint())
	}

	// Mutually exclusive endpoint and region.
	if _, err := NewClient(WithEndpoint("https://api.semcache.io"), WithRegion("us-east-1")); err == nil {
		t.Fatal("expected error when both WithEndpoint and WithRegion are provided")
	}

	invalidRegions := []string{
		"",
		"a",
		strings.Repeat("a", 33),
		"US-east-1",
		"-us-east-1",
		"us-east-1-",
		"us--east-1",
		"1us-east",
		" us-east-1",
		"us-east-1 ",
		"us_east_1",
	}
	for _, r := range invalidRegions {
		if _, err := NewClient(WithRegion(r)); err == nil {
			t.Fatalf("expected error for invalid region %q", r)
		}
	}

	invalidEndpoints := []string{
		"",
		"ftp://api.semcache.io",
		"https://",
		"https://api.semcache.io?foo=bar",
		"https://api.semcache.io#frag",
	}
	for _, ep := range invalidEndpoints {
		if _, err := NewClient(WithEndpoint(ep)); err == nil {
			t.Fatalf("expected error for invalid endpoint %q", ep)
		}
	}

	if _, err := NewClient(WithCallTimeout(0)); err == nil {
		t.Fatal("expected error for zero call timeout")
	}
	if _, err := NewClient(WithGetTimeout(-time.Second)); err == nil {
		t.Fatal("expected error for negative get timeout")
	}
	if _, err := NewClient(WithRetryPolicy(RetryPolicy{MaxAttempts: 0})); err == nil {
		t.Fatal("expected error for MaxAttempts == 0")
	}
	if _, err := NewClient(WithRetryPolicy(RetryPolicy{MaxAttempts: 2, InitialBackoff: -1})); err == nil {
		t.Fatal("expected error for negative InitialBackoff")
	}
	if _, err := NewClient(WithRetryPolicy(RetryPolicy{MaxAttempts: 2, InitialBackoff: time.Second, MaxBackoff: 100 * time.Millisecond})); err == nil {
		t.Fatal("expected error when MaxBackoff < InitialBackoff")
	}
	if _, err := NewClient(WithHTTPClient(nil)); err == nil {
		t.Fatal("expected error for nil HTTPClient")
	}

	// Passing custom *http.Client must not mutate the caller's CheckRedirect.
	customHC := &http.Client{}
	if _, err := NewClient(WithHTTPClient(customHC)); err != nil {
		t.Fatalf("NewClient with customHC: %v", err)
	}
	if customHC.CheckRedirect != nil {
		t.Fatal("NewClient must not mutate caller's *http.Client")
	}
}

func TestShouldCallAllNinePlumbingEndpoints(t *testing.T) {
	ctx := context.Background()
	seenPaths := map[string]int{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths[r.Method+" "+r.URL.Path]++
		if got := r.Header.Get("Authorization"); got != "Bearer sk_test_123" {
			t.Errorf("Authorization = %q, want Bearer sk_test_123", got)
		}
		if got := r.Header.Get("Accept"); got != "application/json" {
			t.Errorf("Accept = %q, want application/json", got)
		}
		if got := r.Header.Get("User-Agent"); got != "semcache-go/"+Version {
			t.Errorf("User-Agent = %q, want %q", got, "semcache-go/"+Version)
		}

		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")

		switch r.Method + " " + r.URL.Path {
		case "GET /v1/regions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"global_endpoint": "https://api.semcache.io",
				"regions": []map[string]any{
					{
						"id":                 "us-east-1",
						"label":              "US East (Virginia)",
						"short_label":        "US East",
						"endpoint":           "https://us-east-1.api.semcache.io",
						"accepts_new_caches": true,
					},
				},
			})
		case "POST /v1/caches/" + testCacheID + "/get":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			if req["bundle_id"] != "docs/q1.pdf" || req["question"] != "Q1 revenue?" {
				t.Errorf("unexpected /get body: %s", string(body))
			}
			if _, hasThreshold := req["threshold"]; hasThreshold {
				t.Errorf("/get body must never contain threshold: %s", string(body))
			}
			if req["consistent"] != true {
				t.Errorf("expected consistent=true, got %#v", req["consistent"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":  testCacheID,
				"encrypted": false,
				"candidates": []map[string]any{
					{
						"question":    "What was Q1 revenue?",
						"answer":      "$42.5M",
						"etag":        "etag-1",
						"probability": 0.96,
						"matched_by":  "meaning",
						// revision omitted to verify default 1
					},
				},
			})
		case "POST /v1/caches/" + testCacheID + "/set":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			if req["bundle_id"] != "docs/q1.pdf" || req["answer"] != "$42.5M" {
				t.Errorf("unexpected /set body: %s", string(body))
			}
			if req["expire_at"] != "2026-12-31T23:59:59Z" {
				t.Errorf("unexpected expire_at: %#v", req["expire_at"])
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID,
				"stored":   true,
				"etag":     "etag-2",
				"revision": 2,
			})
		case "POST /v1/caches/" + testCacheID + "/delete":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			if req["bundle_id"] != "docs/q1.pdf" || req["question"] != "Q1 revenue?" {
				t.Errorf("unexpected /delete body: %s", string(body))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID,
				"deleted":  true,
			})
		case "POST /v1/caches/" + testCacheID + "/delete-bundle":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			if req["bundle_id"] != "docs/q1.pdf" {
				t.Errorf("unexpected /delete-bundle body: %s", string(body))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID,
				"deleted":  true,
			})
		case "POST /v1/caches/" + testCacheID + "/diff":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			if req["from_version"] != "v1" || req["to_version"] != "v2" {
				t.Errorf("unexpected /diff body: %s", string(body))
			}
			if _, hasThreshold := req["threshold"]; hasThreshold {
				t.Errorf("/diff body must never contain threshold: %s", string(body))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":       testCacheID,
				"encrypted":      false,
				"question":       "Q1 revenue?",
				"answer_changed": true,
				"from": map[string]any{
					"bundle_version": "v1",
					"candidate": map[string]any{
						"question":    "Q1 revenue?",
						"answer":      "$40M",
						"etag":        "e1",
						"revision":    1,
						"probability": 1.0,
						"matched_by":  "exact_text",
					},
				},
				"to": map[string]any{
					"bundle_version": "v2",
					"candidate": map[string]any{
						"question":    "Q1 revenue?",
						"answer":      "$42.5M",
						"etag":        "e2",
						"revision":    2,
						"probability": 1.0,
						"matched_by":  "exact_text",
					},
				},
			})
		case "POST /v1/caches/" + testCacheID + "/entries":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":  testCacheID,
				"encrypted": false,
				"items": []map[string]any{
					{
						"id":             "entry-1",
						"bundle_id":      "docs/q1.pdf",
						"bundle_version": "v2",
						"question":       "Empty?",
						"answer":         "",
						"answer_bytes":   0,
						"etag":           "e2",
						"created_at":     "2026-01-01T00:00:00Z",
						"updated_at":     "2026-01-01T00:00:00Z",
					},
				},
				"next_cursor": "cur-1",
			})
		case "POST /v1/caches/" + testCacheID + "/bundles":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"bundle_id":     "docs/q1.pdf",
						"created_at":    "2026-01-01T00:00:00Z",
						"version_count": 2,
						"entry_count":   5,
					},
				},
				"next_cursor": "",
			})
		case "POST /v1/caches/" + testCacheID + "/versions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{
						"bundle_version":   "v2",
						"previous_version": "v1",
						"first_seen_at":    "2026-01-02T00:00:00Z",
					},
				},
			})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv)

	// 1. ListRegions
	regions, err := c.ListRegions(ctx)
	if err != nil {
		t.Fatalf("ListRegions: %v", err)
	}
	if regions.GlobalEndpoint != "https://api.semcache.io" || len(regions.Regions) != 1 || regions.Regions[0].ID != "us-east-1" {
		t.Fatalf("unexpected regions: %+v", regions)
	}

	// 2. Get
	getRes, err := c.Get(ctx, testCacheID, GetRequest{
		BundleID:   "docs/q1.pdf",
		Question:   "Q1 revenue?",
		Consistent: true,
	})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(getRes.Candidates) != 1 || getRes.Candidates[0].Revision != 1 || getRes.Candidates[0].MatchedBy != MatchedByMeaning {
		t.Fatalf("unexpected Get response: %+v", getRes)
	}

	// 3. Set
	exp := time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC)
	setRes, err := c.Set(ctx, testCacheID, SetRequest{
		BundleID: "docs/q1.pdf",
		Question: "Q1 revenue?",
		Answer:   "$42.5M",
		ExpireAt: &exp,
	})
	if err != nil {
		t.Fatalf("Set: %v", err)
	}
	if !setRes.Stored || setRes.ETag != "etag-2" || setRes.Revision != 2 {
		t.Fatalf("unexpected Set response: %+v", setRes)
	}

	// 4. Delete
	delRes, err := c.Delete(ctx, testCacheID, DeleteRequest{BundleID: "docs/q1.pdf", Question: "Q1 revenue?"})
	if err != nil || !delRes.Deleted {
		t.Fatalf("Delete: %+v, err=%v", delRes, err)
	}

	// 5. DeleteBundle
	delBundleRes, err := c.DeleteBundle(ctx, testCacheID, "docs/q1.pdf")
	if err != nil || !delBundleRes.Deleted {
		t.Fatalf("DeleteBundle: %+v, err=%v", delBundleRes, err)
	}

	// 6. Diff
	diffRes, err := c.Diff(ctx, testCacheID, DiffRequest{
		BundleID:    "docs/q1.pdf",
		FromVersion: "v1",
		ToVersion:   "v2",
		Question:    "Q1 revenue?",
	})
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if diffRes.AnswerChanged == nil || !*diffRes.AnswerChanged {
		t.Fatalf("expected AnswerChanged=true, got %+v", diffRes.AnswerChanged)
	}

	// 7. ListEntries (preserves empty string answer pointer & default revision 1)
	entriesRes, err := c.ListEntries(ctx, testCacheID, ListEntriesRequest{IncludeAnswers: true})
	if err != nil {
		t.Fatalf("ListEntries: %v", err)
	}
	if len(entriesRes.Items) != 1 || entriesRes.Items[0].Answer == nil || *entriesRes.Items[0].Answer != "" || entriesRes.Items[0].Revision != 1 {
		t.Fatalf("unexpected ListEntries response: %+v", entriesRes)
	}

	// 8. ListBundles
	bundlesRes, err := c.ListBundles(ctx, testCacheID, ListBundlesRequest{Match: "docs/*"})
	if err != nil {
		t.Fatalf("ListBundles: %v", err)
	}
	if len(bundlesRes.Items) != 1 || bundlesRes.Items[0].EntryCount != 5 {
		t.Fatalf("unexpected ListBundles response: %+v", bundlesRes)
	}

	// 9. BundleVersions
	verRes, err := c.BundleVersions(ctx, testCacheID, VersionsRequest{BundleID: "docs/q1.pdf"})
	if err != nil {
		t.Fatalf("BundleVersions: %v", err)
	}
	if len(verRes.Items) != 1 || verRes.Items[0].PreviousVersion != "v1" {
		t.Fatalf("unexpected BundleVersions response: %+v", verRes)
	}

	if len(seenPaths) != 9 {
		t.Fatalf("expected all 9 endpoints called, saw %d: %v", len(seenPaths), seenPaths)
	}
}

func TestShouldEncryptAndDecryptTransparentlyIncludingDiffRecomputation(t *testing.T) {
	ctx := context.Background()
	key, err := GenerateKey()
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	kr, err := NewKeyring(key)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}

	storedByVer := map[string]string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/caches/" + testCacheID + "/set":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			if req["answer_encrypted"] != true {
				t.Errorf("expected answer_encrypted=true, got %#v", req["answer_encrypted"])
			}
			rawAns, _ := req["answer"].(string)
			if strings.Contains(rawAns, "$42.5M") || strings.Contains(rawAns, "$45.0M") {
				t.Errorf("plaintext leaked onto the wire: %q", rawAns)
			}
			ver, _ := req["bundle_version"].(string)
			if ver == "" {
				ver = DefaultBundleVersion
			}
			storedByVer[ver] = rawAns
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID,
				"stored":   true,
				"etag":     "e-" + ver,
				"revision": 1,
			})
		case "/v1/caches/" + testCacheID + "/get":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			ver, _ := req["bundle_version"].(string)
			if ver == "" {
				ver = DefaultBundleVersion
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":  testCacheID,
				"encrypted": true,
				"candidates": []map[string]any{
					{
						"question":    "What was Q1 revenue?",
						"answer":      storedByVer[ver],
						"etag":        "e-" + ver,
						"revision":    1,
						"probability": 1.0,
						"matched_by":  "exact_text",
					},
					{
						// Undecryptable candidate should be skipped rather than returning raw ciphertext.
						"question":    "Corrupt candidate",
						"answer":      base64.StdEncoding.EncodeToString([]byte("not-valid-payload")),
						"etag":        "e-bad",
						"revision":    1,
						"probability": 0.8,
						"matched_by":  "meaning",
					},
				},
			})
		case "/v1/caches/" + testCacheID + "/diff":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			fromVer, _ := req["from_version"].(string)
			toVer, _ := req["to_version"].(string)
			makeSide := func(v string) map[string]any {
				s := map[string]any{"bundle_version": v}
				if ans, ok := storedByVer[v]; ok {
					s["candidate"] = map[string]any{
						"question":    "What was Q1 revenue?",
						"answer":      ans,
						"etag":        "e-" + v,
						"revision":    1,
						"probability": 1.0,
						"matched_by":  "exact_text",
					}
				} else {
					s["reason"] = "no_entries"
				}
				return s
			}
			// Server leaves answer_changed null on encrypted caches; SDK must recompute locally.
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":       testCacheID,
				"encrypted":      true,
				"question":       "What was Q1 revenue?",
				"from":           makeSide(fromVer),
				"to":             makeSide(toVer),
				"answer_changed": nil,
			})
		case "/v1/caches/" + testCacheID + "/entries":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":  testCacheID,
				"encrypted": true,
				"items": []map[string]any{
					{
						"id":             "1",
						"bundle_id":      "docs/q1.pdf",
						"bundle_version": "v1",
						"question":       "What was Q1 revenue?",
						"answer":         storedByVer["v1"],
						"answer_bytes":   100,
						"etag":           "e-v1",
						"revision":       1,
						"created_at":     "2026-01-01T00:00:00Z",
						"updated_at":     "2026-01-01T00:00:00Z",
					},
					{
						"id":             "2",
						"bundle_id":      "docs/q1.pdf",
						"bundle_version": "v1",
						"question":       "Corrupt entry",
						"answer":         "!!!bad!!!",
						"answer_bytes":   10,
						"etag":           "e-bad",
						"revision":       1,
						"created_at":     "2026-01-01T00:00:00Z",
						"updated_at":     "2026-01-01T00:00:00Z",
					},
				},
			})
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv, WithKeyring(kr))

	// Store default version, v1, v1-same, and v2.
	if _, err := c.Set(ctx, testCacheID, SetRequest{BundleID: "docs/q1.pdf", Question: "What was Q1 revenue?", Answer: "$42.5M"}); err != nil {
		t.Fatalf("Set default: %v", err)
	}
	if _, err := c.Set(ctx, testCacheID, SetRequest{BundleID: "docs/q1.pdf", BundleVersion: "v1", Question: "What was Q1 revenue?", Answer: "$42.5M"}); err != nil {
		t.Fatalf("Set v1: %v", err)
	}
	if _, err := c.Set(ctx, testCacheID, SetRequest{BundleID: "docs/q1.pdf", BundleVersion: "v1-copy", Question: "What was Q1 revenue?", Answer: "$42.5M"}); err != nil {
		t.Fatalf("Set v1-copy: %v", err)
	}
	if _, err := c.Set(ctx, testCacheID, SetRequest{BundleID: "docs/q1.pdf", BundleVersion: "v2", Question: "What was Q1 revenue?", Answer: "$45.0M"}); err != nil {
		t.Fatalf("Set v2: %v", err)
	}

	// Get decrypts valid candidate and drops undecryptable candidate.
	got, err := c.Get(ctx, testCacheID, GetRequest{BundleID: "docs/q1.pdf", Question: "What was Q1 revenue?"})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if len(got.Candidates) != 1 || got.Candidates[0].Answer != "$42.5M" {
		t.Fatalf("unexpected decrypted candidates: %+v", got.Candidates)
	}

	// Diff v1 vs v2 -> AnswerChanged = true.
	diffChanged, err := c.Diff(ctx, testCacheID, DiffRequest{
		BundleID:    "docs/q1.pdf",
		FromVersion: "v1",
		ToVersion:   "v2",
		Question:    "What was Q1 revenue?",
	})
	if err != nil {
		t.Fatalf("Diff v1->v2: %v", err)
	}
	if diffChanged.AnswerChanged == nil || !*diffChanged.AnswerChanged {
		t.Fatalf("expected AnswerChanged=true, got %v", diffChanged.AnswerChanged)
	}
	if diffChanged.From.Candidate.Answer != "$42.5M" || diffChanged.To.Candidate.Answer != "$45.0M" {
		t.Fatalf("unexpected diff decrypted answers: from=%+v to=%+v", diffChanged.From.Candidate, diffChanged.To.Candidate)
	}

	// Diff v1 vs v1-copy (same plaintext, different ciphertexts) -> AnswerChanged = false!
	diffSame, err := c.Diff(ctx, testCacheID, DiffRequest{
		BundleID:    "docs/q1.pdf",
		FromVersion: "v1",
		ToVersion:   "v1-copy",
		Question:    "What was Q1 revenue?",
	})
	if err != nil {
		t.Fatalf("Diff v1->v1-copy: %v", err)
	}
	if diffSame.AnswerChanged == nil || *diffSame.AnswerChanged {
		t.Fatalf("expected AnswerChanged=false for identical decrypted answers, got %v", diffSame.AnswerChanged)
	}

	// Diff with missing side -> AnswerChanged = nil.
	diffMissing, err := c.Diff(ctx, testCacheID, DiffRequest{
		BundleID:    "docs/q1.pdf",
		FromVersion: "v1",
		ToVersion:   "v-missing",
		Question:    "What was Q1 revenue?",
	})
	if err != nil {
		t.Fatalf("Diff missing: %v", err)
	}
	if diffMissing.AnswerChanged != nil {
		t.Fatalf("expected AnswerChanged=nil when one side missing, got %v", *diffMissing.AnswerChanged)
	}

	// ListEntries decrypts valid answer and drops corrupt answer to nil.
	list, err := c.ListEntries(ctx, testCacheID, ListEntriesRequest{IncludeAnswers: true})
	if err != nil {
		t.Fatalf("ListEntries: %v", err)
	}
	if len(list.Items) != 2 {
		t.Fatalf("expected 2 entries, got %d", len(list.Items))
	}
	if list.Items[0].Answer == nil || *list.Items[0].Answer != "$42.5M" {
		t.Fatalf("expected decrypted entry answer $42.5M, got %v", list.Items[0].Answer)
	}
	if list.Items[1].Answer != nil {
		t.Fatalf("expected undecryptable entry answer to be nil, got %q", *list.Items[1].Answer)
	}
}

func TestShouldValidateSetAndQueryInputsClientSide(t *testing.T) {
	ctx := context.Background()
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	future := time.Now().Add(time.Hour)
	zeroTime := time.Time{}

	invalidSets := []struct {
		name string
		req  SetRequest
	}{
		{"expire_in_seconds_and_expire_at", SetRequest{BundleID: "b", Question: "q", Answer: "a", ExpireInSeconds: 60, ExpireAt: &future}},
		{"zero_expire_at", SetRequest{BundleID: "b", Question: "q", Answer: "a", ExpireAt: &zeroTime}},
		{"zero_if_revision", SetRequest{BundleID: "b", Question: "q", Answer: "a", IfRevision: Ptr(uint64(0))}},
		{"only_if_new_and_if_match", SetRequest{BundleID: "b", Question: "q", Answer: "a", OnlyIfNew: true, IfMatch: "etag-1"}},
		{"only_if_new_and_if_revision", SetRequest{BundleID: "b", Question: "q", Answer: "a", OnlyIfNew: true, IfRevision: Ptr(uint64(1))}},
		{"if_match_and_if_revision", SetRequest{BundleID: "b", Question: "q", Answer: "a", IfMatch: "etag-1", IfRevision: Ptr(uint64(2))}},
		{"all_three_conditionals", SetRequest{BundleID: "b", Question: "q", Answer: "a", OnlyIfNew: true, IfMatch: "etag-1", IfRevision: Ptr(uint64(2))}},
	}
	for _, tc := range invalidSets {
		t.Run(tc.name, func(t *testing.T) {
			_, err := c.Set(ctx, testCacheID, tc.req)
			var se *Error
			if !errors.As(err, &se) || se.Kind != ErrorInvalidInput {
				t.Fatalf("expected invalid_input *Error, got %v", err)
			}
		})
	}

	if _, err := c.Get(ctx, "", GetRequest{BundleID: "b", Question: "q"}); err == nil {
		t.Fatal("expected error for empty cacheID")
	}
	if _, err := c.Get(ctx, "bad/id", GetRequest{BundleID: "b", Question: "q"}); err == nil {
		t.Fatal("expected error for cacheID containing slash")
	}
	if _, err := c.Get(ctx, testCacheID, GetRequest{BundleID: "b", Question: "q", K: -1}); err == nil {
		t.Fatal("expected error for negative K")
	}
	if _, err := c.ListEntries(ctx, testCacheID, ListEntriesRequest{Limit: -5}); err == nil {
		t.Fatal("expected error for negative limit")
	}
	if _, err := c.ListBundles(ctx, testCacheID, ListBundlesRequest{Limit: -1}); err == nil {
		t.Fatal("expected error for negative limit")
	}
	if _, err := c.BundleVersions(ctx, testCacheID, VersionsRequest{BundleID: "b", Limit: -1}); err == nil {
		t.Fatal("expected error for negative limit")
	}

	if calls != 0 {
		t.Fatalf("expected 0 HTTP calls on client-side validation errors, got %d", calls)
	}
}

func TestShouldDecode421WrongRegionAndProblemDetails(t *testing.T) {
	ctx := context.Background()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/caches/" + testCacheID + "/get":
			w.Header().Set("Content-Type", "application/problem+json")
			w.Header().Set("X-Request-Id", "hdr-req-id")
			w.WriteHeader(http.StatusMisdirectedRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"type":       "https://semcache.io/errors/wrong-region",
				"title":      "Wrong region",
				"status":     421,
				"detail":     "Cache is hosted in eu-central-1",
				"kind":       "wrong_region",
				"request_id": "req-421-abc",
				"region":     "eu-central-1",
				"endpoint":   "https://eu-central-1.api.semcache.io",
			})
		case "/v1/caches/" + testCacheID + "/set":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"kind":       "invalid_input",
				"detail":     "Validation failed",
				"request_id": "req-400",
				"fields": []map[string]any{
					{"field": "question", "message": "must not be empty"},
				},
			})
		case "/v1/caches/" + testCacheID + "/delete-bundle":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"kind":   "invalid_input",
				"title":  "Invalid request",
				"fields": map[string]any{"bundle_id": "must not be empty"},
			})
		case "/v1/caches/" + testCacheID + "/delete":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("X-Request-Id", "req-plain-502")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte("bad gateway"))
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv)

	_, err := c.Get(ctx, testCacheID, GetRequest{BundleID: "b", Question: "q"})
	var se *Error
	if !errors.As(err, &se) {
		t.Fatalf("expected *Error, got %v", err)
	}
	if se.Kind != ErrorWrongRegion || se.Status != 421 || se.Region != "eu-central-1" || se.Endpoint != "https://eu-central-1.api.semcache.io" || se.RequestID != "req-421-abc" {
		t.Fatalf("unexpected 421 Error: %+v", se)
	}
	if se.IsRetryable() || se.IsDegradable() {
		t.Fatal("421 wrong_region must not be retryable or degradable")
	}
	if !strings.Contains(se.Error(), "wrong_region") || !strings.Contains(se.Error(), "eu-central-1") {
		t.Fatalf("unexpected Error() string: %s", se.Error())
	}

	_, err = c.Set(ctx, testCacheID, SetRequest{BundleID: "b", Question: "", Answer: "a"})
	se = nil
	if !errors.As(err, &se) || se.Kind != ErrorInvalidInput || len(se.Fields) != 1 || se.Fields[0].Field != "question" {
		t.Fatalf("unexpected 400 Error: %+v", se)
	}

	_, err = c.DeleteBundle(ctx, testCacheID, "")
	se = nil
	if !errors.As(err, &se) || se.Kind != ErrorInvalidInput || se.Detail != "Invalid request" || len(se.Fields) != 1 || se.Fields[0].Field != "bundle_id" {
		t.Fatalf("unexpected map-fields 400 Error: %+v", se)
	}

	_, err = c.Delete(ctx, testCacheID, DeleteRequest{BundleID: "b", Question: "q"})
	se = nil
	if !errors.As(err, &se) || se.Kind != ErrorUnavailable || se.Status != 502 || se.RequestID != "req-plain-502" {
		t.Fatalf("unexpected 502 Error: %+v", se)
	}
	if !se.IsRetryable() || !se.IsDegradable() {
		t.Fatal("502 unavailable must be retryable and degradable")
	}
}

func TestShouldNeverEmitThresholdInGetAndDiffJSONPayloads(t *testing.T) {
	if Version != "0.3.1" {
		t.Fatalf("Version = %q, want %q", Version, "0.3.1")
	}

	getJSON, err := json.Marshal(GetRequest{
		BundleID:      "docs/q1.pdf",
		BundleVersion: "v1",
		Question:      "What was Q1 revenue?",
		K:             3,
		Consistent:    true,
	})
	if err != nil {
		t.Fatalf("marshal GetRequest: %v", err)
	}
	var getMap map[string]any
	if err := json.Unmarshal(getJSON, &getMap); err != nil {
		t.Fatalf("unmarshal GetRequest JSON: %v", err)
	}
	if _, exists := getMap["threshold"]; exists {
		t.Fatalf("GetRequest JSON must not contain threshold: %s", string(getJSON))
	}

	diffJSON, err := json.Marshal(DiffRequest{
		BundleID:    "docs/q1.pdf",
		FromVersion: "v1",
		ToVersion:   "v2",
		Question:    "What was Q1 revenue?",
	})
	if err != nil {
		t.Fatalf("marshal DiffRequest: %v", err)
	}
	var diffMap map[string]any
	if err := json.Unmarshal(diffJSON, &diffMap); err != nil {
		t.Fatalf("unmarshal DiffRequest JSON: %v", err)
	}
	if _, exists := diffMap["threshold"]; exists {
		t.Fatalf("DiffRequest JSON must not contain threshold: %s", string(diffJSON))
	}

	var seenGet, seenDiff int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("User-Agent"); got != "semcache-go/0.3.1" {
			t.Errorf("User-Agent = %q, want semcache-go/0.3.1", got)
		}
		body, _ := io.ReadAll(r.Body)
		var payload map[string]any
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Errorf("unmarshal request body on %s: %v", r.URL.Path, err)
		}
		if _, exists := payload["threshold"]; exists {
			t.Errorf("%s payload must never contain threshold: %s", r.URL.Path, string(body))
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/caches/" + testCacheID + "/get":
			seenGet++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":   testCacheID,
				"encrypted":  false,
				"candidates": []any{},
				"reason":     "no_entries",
			})
		case "/v1/caches/" + testCacheID + "/diff":
			seenDiff++
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":  testCacheID,
				"encrypted": false,
				"question":  "What was Q1 revenue?",
				"from":      map[string]any{"bundle_version": "v1", "reason": "no_entries"},
				"to":        map[string]any{"bundle_version": "v2", "reason": "no_entries"},
			})
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	c := newTestClient(t, srv)
	cache, err := c.Cache(testCacheID)
	if err != nil {
		t.Fatalf("client.Cache: %v", err)
	}
	bundle := cache.Bundle("docs/q1.pdf", "v1")

	if _, err := c.Get(ctx, testCacheID, GetRequest{BundleID: "docs/q1.pdf", Question: "Q?"}); err != nil {
		t.Fatalf("Client.Get: %v", err)
	}
	if _, err := bundle.Get(ctx, "Q?", WithGetK(2), WithGetConsistent(true)); err != nil {
		t.Fatalf("Bundle.Get: %v", err)
	}
	if _, err := c.Diff(ctx, testCacheID, DiffRequest{BundleID: "docs/q1.pdf", FromVersion: "v1", ToVersion: "v2", Question: "Q?"}); err != nil {
		t.Fatalf("Client.Diff: %v", err)
	}
	if _, err := bundle.Diff(ctx, "v1", "v2", "Q?"); err != nil {
		t.Fatalf("Bundle.Diff: %v", err)
	}

	if seenGet != 2 || seenDiff != 2 {
		t.Fatalf("expected 2 /get and 2 /diff calls, got /get=%d /diff=%d", seenGet, seenDiff)
	}
}

func TestShouldFollowVerified421RegionRedirectsAndCachePerCacheID(t *testing.T) {
	ctx := context.Background()
	var targetHits, globalHits int

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits++
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/set") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID,
				"stored":   true,
				"etag":     strings.Repeat("ee", 32),
				"revision": 1,
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cache_id":   testCacheID,
			"encrypted":  false,
			"candidates": []any{},
			"reason":     "no_entries",
		})
	}))
	defer targetSrv.Close()

	globalSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		globalHits++
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusMisdirectedRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":   421,
			"kind":     "wrong_region",
			"detail":   "Hosted in eu-central-1",
			"region":   "eu-central-1",
			"endpoint": targetSrv.URL + "/",
		})
	}))
	defer globalSrv.Close()

	c, err := NewClient(
		WithEndpoint(globalSrv.URL),
		WithAPIKey("semc_test"),
		WithFollowRegionRedirects(true),
		WithRetryPolicy(RetryPolicy{MaxAttempts: 1}),
		WithHTTPClient(globalSrv.Client()),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}

	if _, err := c.Get(ctx, testCacheID, GetRequest{BundleID: "b1", Question: "Q?"}); err != nil {
		t.Fatalf("Get with 421 redirect: %v", err)
	}
	// Second call (conditional Set with retryable=false) goes directly to cached regional server.
	setRes, err := c.Set(ctx, testCacheID, SetRequest{
		BundleID:  "b1",
		Question:  "Q?",
		Answer:    "A",
		OnlyIfNew: true,
	})
	if err != nil || !setRes.Stored {
		t.Fatalf("Set on cached regional endpoint failed: res=%+v err=%v", setRes, err)
	}
	if globalHits != 1 || targetHits != 2 {
		t.Fatalf("expected globalHits=1 targetHits=2, got global=%d target=%d", globalHits, targetHits)
	}
}

func TestShouldRejectUntrusted421RedirectTargetsAndPreventLoops(t *testing.T) {
	// Verify production/staging host allowlist strictly blocks untrusted redirects & downgrades.
	validCases := [][3]string{
		{"https://eu-central-1.api.semcache.io/", "https://api.semcache.io", "https://eu-central-1.api.semcache.io"},
		{"https://us-east-1.api.staging.semcache.io", "https://api.staging.semcache.io", "https://us-east-1.api.staging.semcache.io"},
	}
	for _, tc := range validCases {
		got, ok := resolveTrustedRedirectEndpoint(tc[0], tc[1])
		if !ok || got != tc[2] {
			t.Fatalf("expected trusted redirect %q from %q -> %q, got (%q, %v)", tc[0], tc[1], tc[2], got, ok)
		}
	}

	invalidTargets := []string{
		"https://evil.example.com",
		"https://api.semcache.io.evil.com",
		"http://eu-central-1.api.semcache.io",
		"https://user:pass@eu-central-1.api.semcache.io",
		"https://eu-central-1.api.semcache.io:8443",
		"https://eu-central-1.api.semcache.io/extra",
		"https://eu-central-1.api.staging.semcache.io",
	}
	for _, bad := range invalidTargets {
		if got, ok := resolveTrustedRedirectEndpoint(bad, "https://api.semcache.io"); ok {
			t.Fatalf("expected untrusted redirect %q to be rejected, got %q", bad, got)
		}
	}

	// Single-hop loop guard over real HTTP servers.
	ctx := context.Background()
	var hitsA, hitsB int
	var srvA, srvB *httptest.Server
	srvB = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsB++
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusMisdirectedRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":   421,
			"kind":     "wrong_region",
			"detail":   "Loop back",
			"endpoint": srvA.URL,
		})
	}))
	defer srvB.Close()
	srvA = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsA++
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusMisdirectedRequest)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status":   421,
			"kind":     "wrong_region",
			"detail":   "Try B",
			"endpoint": srvB.URL,
		})
	}))
	defer srvA.Close()

	c, err := NewClient(
		WithEndpoint(srvA.URL),
		WithAPIKey("semc_test"),
		WithFollowRegionRedirects(true),
		WithHTTPClient(srvA.Client()),
	)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	_, err = c.Set(ctx, testCacheID, SetRequest{
		BundleID:  "b1",
		Question:  "Q?",
		Answer:    "A",
		OnlyIfNew: true,
	})
	var se *Error
	if !errors.As(err, &se) || se.Kind != ErrorWrongRegion {
		t.Fatalf("expected 421 wrong_region on loop, got %v", err)
	}
	if hitsA != 1 || hitsB != 1 {
		t.Fatalf("expected exactly 1 hop (hitsA=1, hitsB=1), got hitsA=%d hitsB=%d", hitsA, hitsB)
	}
}

func TestShouldSanitizeControlCharsBeforeAADBindingAndWireSend(t *testing.T) {
	ctx := context.Background()
	key, _ := GenerateKey()
	kr, _ := NewKeyring(key)

	var storedQ, storedA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "/set") {
			storedQ = req["question"].(string)
			storedA = req["answer"].(string)
			_ = json.NewEncoder(w).Encode(map[string]any{"cache_id": testCacheID, "stored": true, "etag": "e1", "revision": 1})
			return
		}
		if req["question"].(string) != storedQ {
			t.Errorf("get question %q != stored %q", req["question"], storedQ)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cache_id":  testCacheID,
			"encrypted": true,
			"candidates": []map[string]any{{
				"question":    storedQ,
				"answer":      storedA,
				"etag":        "e1",
				"revision":    1,
				"probability": 1.0,
				"matched_by":  "exact_text",
			}},
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv, WithKeyring(kr))
	dirty := "What\x00 is\x07 Q1\n\trevenue?\x7f\u009b"
	expected := "What is Q1\n\trevenue?"
	if got := SanitizeQuestion(dirty); got != expected {
		t.Fatalf("SanitizeQuestion = %q, want %q", got, expected)
	}
	if _, err := c.Set(ctx, testCacheID, SetRequest{BundleID: "b1", Question: dirty, Answer: "$42M"}); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if storedQ != expected {
		t.Fatalf("wire question = %q, want %q", storedQ, expected)
	}
	got, err := c.Get(ctx, testCacheID, GetRequest{BundleID: "b1", Question: dirty})
	if err != nil || len(got.Candidates) != 1 || got.Candidates[0].Answer != "$42M" {
		t.Fatalf("Get: res=%+v err=%v", got, err)
	}
}

func TestShouldFailClosedOnMissingOrMismatchedKeyring(t *testing.T) {
	ctx := context.Background()
	var encrypted atomic.Bool
	encrypted.Store(true)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isEnc := encrypted.Load()
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/get"):
			ans := "plaintext"
			if isEnc {
				ans = "ciphertext-b64"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":  testCacheID,
				"encrypted": isEnc,
				"candidates": []map[string]any{{
					"question":    "Q?",
					"answer":      ans,
					"etag":        "e1",
					"revision":    1,
					"probability": 1.0,
					"matched_by":  "exact_text",
				}},
			})
		case strings.HasSuffix(r.URL.Path, "/diff"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":  testCacheID,
				"encrypted": isEnc,
				"question":  "Q?",
				"from":      map[string]any{"bundle_version": "v1", "reason": "no_entries"},
				"to":        map[string]any{"bundle_version": "v2", "reason": "no_entries"},
			})
		case strings.HasSuffix(r.URL.Path, "/entries"):
			item := map[string]any{
				"id": "1", "bundle_id": "b1", "bundle_version": "v1",
				"question": "Q?", "answer_bytes": 9, "etag": "e1",
				"created_at": "t", "updated_at": "t",
			}
			if req["include_answers"] == true {
				if isEnc {
					item["answer"] = "ciphertext-b64"
				} else {
					item["answer"] = "plaintext"
				}
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":  testCacheID,
				"encrypted": isEnc,
				"items":     []map[string]any{item},
			})
		}
	}))
	defer srv.Close()

	// 1. encrypted=true with no keyring fails closed on get/diff/listEntries(include_answers=true).
	noKeyClient := newTestClient(t, srv)
	for name, fn := range map[string]func() error{
		"get": func() error {
			_, err := noKeyClient.Get(ctx, testCacheID, GetRequest{BundleID: "b1", Question: "Q?"})
			return err
		},
		"diff": func() error {
			_, err := noKeyClient.Diff(ctx, testCacheID, DiffRequest{BundleID: "b1", FromVersion: "v1", ToVersion: "v2", Question: "Q?"})
			return err
		},
		"entries_with_answers": func() error {
			_, err := noKeyClient.ListEntries(ctx, testCacheID, ListEntriesRequest{IncludeAnswers: true})
			return err
		},
	} {
		err := fn()
		var se *Error
		if !errors.As(err, &se) || se.Kind != ErrorInvalidInput {
			t.Fatalf("%s: expected invalid_input when keyring missing, got %v", name, err)
		}
	}
	// Metadata-only ListEntries succeeds without keyring.
	if res, err := noKeyClient.ListEntries(ctx, testCacheID, ListEntriesRequest{}); err != nil || len(res.Items) != 1 {
		t.Fatalf("metadata-only ListEntries failed: res=%+v err=%v", res, err)
	}

	// 2. encrypted=false with keyring configured rejects downgrade unless WithCacheKeyring(nil) is used.
	encrypted.Store(false)
	key, _ := GenerateKey()
	kr, _ := NewKeyring(key)
	keyedClient := newTestClient(t, srv, WithKeyring(kr))
	if _, err := keyedClient.Get(ctx, testCacheID, GetRequest{BundleID: "b1", Question: "Q?"}); err == nil {
		t.Fatal("expected plaintext downgrade rejection on Get")
	}
	if _, err := keyedClient.Diff(ctx, testCacheID, DiffRequest{BundleID: "b1", FromVersion: "v1", ToVersion: "v2", Question: "Q?"}); err == nil {
		t.Fatal("expected plaintext downgrade rejection on Diff")
	}
	if _, err := keyedClient.ListEntries(ctx, testCacheID, ListEntriesRequest{IncludeAnswers: true}); err == nil {
		t.Fatal("expected plaintext downgrade rejection on ListEntries(IncludeAnswers=true)")
	}
	plainHandle, err := keyedClient.Cache(testCacheID, WithCacheKeyring(nil))
	if err != nil {
		t.Fatalf("Cache(WithCacheKeyring(nil)): %v", err)
	}
	got, err := plainHandle.Get(ctx, GetRequest{BundleID: "b1", Question: "Q?"})
	if err != nil || len(got.Candidates) != 1 || got.Candidates[0].Answer != "plaintext" {
		t.Fatalf("plainHandle.Get failed: res=%+v err=%v", got, err)
	}
}

func TestShouldBindDiffDecryptionToRequestedVersionsNotServerClaimedVersions(t *testing.T) {
	ctx := context.Background()
	key, _ := GenerateKey()
	kr, _ := NewKeyring(key)

	encV1, err := EncryptAnswer(kr, AnswerBinding{
		CacheID:       testCacheID,
		BundleID:      "b1",
		BundleVersion: "v1",
		Question:      "Q?",
	}, "answer-from-v1")
	if err != nil {
		t.Fatalf("EncryptAnswer: %v", err)
	}
	encV1B64 := base64.StdEncoding.EncodeToString(encV1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cache_id":  testCacheID,
			"encrypted": true,
			"question":  "Q?",
			"from": map[string]any{
				"bundle_version": "v1",
				"candidate": map[string]any{
					"question": "Q?", "answer": encV1B64, "etag": "e1", "revision": 1, "probability": 1.0, "matched_by": "exact_text",
				},
			},
			"to": map[string]any{
				"bundle_version": "v1",
				"candidate": map[string]any{
					"question": "Q?", "answer": encV1B64, "etag": "e1", "revision": 1, "probability": 1.0, "matched_by": "exact_text",
				},
			},
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv, WithKeyring(kr))
	diff, err := c.Diff(ctx, testCacheID, DiffRequest{BundleID: "b1", FromVersion: "v1", ToVersion: "v2", Question: "Q?"})
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if diff.From.Candidate == nil || diff.From.Candidate.Answer != "answer-from-v1" {
		t.Fatalf("expected From candidate to decrypt under v1, got %+v", diff.From.Candidate)
	}
	if diff.To.Candidate != nil {
		t.Fatalf("expected To candidate encrypted for v1 to fail AAD check under requested to_version=v2, got %+v", diff.To.Candidate)
	}
}

func TestShouldRejectInvalidUTF8InCryptoAndRequests(t *testing.T) {
	ctx := context.Background()
	bad := string([]byte{0xff, 0xfe})
	key, _ := GenerateKey()
	kr, _ := NewKeyring(key)

	if _, err := EncryptAnswer(kr, AnswerBinding{CacheID: testCacheID, BundleID: "b", BundleVersion: "v1", Question: "Q?"}, bad); err == nil {
		t.Fatal("EncryptAnswer must reject invalid UTF-8 plaintext")
	}
	if _, err := EncryptAnswer(kr, AnswerBinding{CacheID: testCacheID, BundleID: bad, BundleVersion: "v1", Question: "Q?"}, "ok"); err == nil {
		t.Fatal("EncryptAnswer must reject invalid UTF-8 bundle_id")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("server must not be called on invalid UTF-8 input: %s", r.URL.Path)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := newTestClient(t, srv)

	if _, err := c.Get(ctx, testCacheID, GetRequest{BundleID: "b", Question: bad}); err == nil {
		t.Fatal("Get must reject invalid UTF-8 question")
	}
	if _, err := c.Set(ctx, testCacheID, SetRequest{BundleID: "b", Question: "q", Answer: bad}); err == nil {
		t.Fatal("Set must reject invalid UTF-8 answer")
	}
	if _, err := c.Delete(ctx, testCacheID, DeleteRequest{BundleID: "b", Question: bad}); err == nil {
		t.Fatal("Delete must reject invalid UTF-8 question")
	}
	if _, err := c.DeleteBundle(ctx, testCacheID, bad); err == nil {
		t.Fatal("DeleteBundle must reject invalid UTF-8 bundle_id")
	}
	if _, err := c.Diff(ctx, testCacheID, DiffRequest{BundleID: "b", FromVersion: "v1", ToVersion: bad, Question: "q"}); err == nil {
		t.Fatal("Diff must reject invalid UTF-8 to_version")
	}
}

func TestShouldRedactCredentialsInFmtAndSlogAcrossClientKeyringCacheBundle(t *testing.T) {
	secretAPIKey := "semc_super_secret_api_key_999"
	rawKey := bytes.Repeat([]byte{0x41}, KeySize)
	kr, err := NewKeyring(rawKey)
	if err != nil {
		t.Fatalf("NewKeyring: %v", err)
	}
	c, err := NewClient(WithAPIKey(secretAPIKey), WithKeyring(kr))
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	cache, err := c.Cache(testCacheID)
	if err != nil {
		t.Fatalf("Cache: %v", err)
	}
	bundle := cache.Bundle("docs/secret", "v1")

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logBuf, nil))
	logger.Info("inspect",
		"client", c,
		"keyring", kr,
		"nil_keyring", (*Keyring)(nil),
		"nil_client", (*Client)(nil),
		"cache", cache,
		"bundle", bundle,
	)

	formatted := strings.Join([]string{
		fmt.Sprintf("%v %+v %#v", c, c, c),
		fmt.Sprintf("%v %+v %#v", kr, *kr, kr),
		fmt.Sprintf("%v %+v %#v", cache, *cache, cache),
		fmt.Sprintf("%v %+v %#v", bundle, *bundle, bundle),
		logBuf.String(),
	}, "\n")

	if strings.Contains(formatted, secretAPIKey) {
		t.Fatalf("API key leaked in formatted/logged output:\n%s", formatted)
	}
	if strings.Contains(formatted, "65 65 65 65") || strings.Contains(formatted, "0x41, 0x41") || strings.Contains(formatted, "AAAAAAAA") {
		t.Fatalf("raw encryption key bytes leaked in formatted/logged output:\n%s", formatted)
	}
}

func TestShouldPreserveHTTPStatusOnOversizedErrorBodyAndRejectOversized2xxAsNonRetryableInternal(t *testing.T) {
	ctx := context.Background()

	t.Run("oversized_4xx_preserves_status_without_retrying", func(t *testing.T) {
		var attempts atomic.Int32
		bigErrBody := bytes.Repeat([]byte("E"), maxErrorBodyBytes+4096)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write(bigErrBody)
		}))
		defer srv.Close()

		c := newTestClient(t, srv, WithRetryPolicy(RetryPolicy{MaxAttempts: 3, InitialBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond}))
		_, err := c.ListRegions(ctx)
		var se *Error
		if !errors.As(err, &se) {
			t.Fatalf("expected *Error, got %v", err)
		}
		if se.Status != http.StatusForbidden || se.Kind != ErrorForbidden {
			t.Fatalf("expected 403 forbidden preserved, got status=%d kind=%s", se.Status, se.Kind)
		}
		if attempts.Load() != 1 {
			t.Fatalf("403 must not be retried, attempts=%d", attempts.Load())
		}
	})

	t.Run("readBoundedBody_sentinel_returns_errResponseTooLarge", func(t *testing.T) {
		_, err := readBoundedBody(bytes.NewReader([]byte("0123456789")), 5)
		if !errors.Is(err, errResponseTooLarge) {
			t.Fatalf("expected errResponseTooLarge, got %v", err)
		}
	})
}

func TestShouldUnmarshalNoCandidatesReasonValues(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		raw  string
		want NoCandidatesReason
	}{
		{"unavailable", NoCandidatesUnavailable},
		{"no_match", NoCandidatesNoMatch},
		{"no_entries", NoCandidatesNoEntries},
	}

	for _, tc := range cases {
		t.Run("json_"+tc.raw, func(t *testing.T) {
			payload := fmt.Sprintf(`{"cache_id":%q,"encrypted":false,"candidates":[],"reason":%q}`, testCacheID, tc.raw)
			var got GetResponse
			if err := json.Unmarshal([]byte(payload), &got); err != nil {
				t.Fatalf("json.Unmarshal: %v", err)
			}
			if got.Reason != tc.want {
				t.Fatalf("GetResponse.Reason = %q, want %q", got.Reason, tc.want)
			}
			if len(got.Candidates) != 0 {
				t.Fatalf("expected 0 candidates, got %d", len(got.Candidates))
			}
		})
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/caches/" + testCacheID + "/get":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":   testCacheID,
				"encrypted":  false,
				"candidates": []any{},
				"reason":     "unavailable",
			})
		case "/v1/caches/" + testCacheID + "/diff":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":  testCacheID,
				"encrypted": false,
				"question":  "Q?",
				"from": map[string]any{
					"bundle_version": "v1",
					"reason":         "unavailable",
				},
				"to": map[string]any{
					"bundle_version": "v2",
					"reason":         "no_match",
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c := newTestClient(t, srv)

	getRes, err := c.Get(ctx, testCacheID, GetRequest{BundleID: "docs/q1.pdf", Question: "Q?"})
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if getRes.Reason != NoCandidatesUnavailable {
		t.Fatalf("Client.Get Reason = %q, want %q", getRes.Reason, NoCandidatesUnavailable)
	}

	diffRes, err := c.Diff(ctx, testCacheID, DiffRequest{
		BundleID:    "docs/q1.pdf",
		FromVersion: "v1",
		ToVersion:   "v2",
		Question:    "Q?",
	})
	if err != nil {
		t.Fatalf("Diff: %v", err)
	}
	if diffRes.From.Reason != NoCandidatesUnavailable || diffRes.To.Reason != NoCandidatesNoMatch {
		t.Fatalf("unexpected diff reasons: from=%q to=%q", diffRes.From.Reason, diffRes.To.Reason)
	}
}

func TestShouldSupportGuardedDeleteAndPreserveUnkeyedDeleteRequestLiterals(t *testing.T) {
	ctx := context.Background()
	var mu sync.Mutex
	var captured []map[string]any
	var return503 atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(bodyBytes, &body)
		if r.Header.Get("Idempotency-Key") == "" {
			t.Errorf("missing Idempotency-Key on delete")
		}
		mu.Lock()
		captured = append(captured, body)
		mu.Unlock()
		if return503.Load() {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "unavailable", "detail": "temporary"})
			return
		}
		deleted := true
		if rev, ok := body["if_revision"].(float64); ok && rev == 99 {
			deleted = false
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"cache_id": testCacheID, "deleted": deleted})
	}))
	defer srv.Close()

	c := newTestClient(t, srv, WithRetryPolicy(RetryPolicy{
		MaxAttempts:    3,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     10 * time.Millisecond,
	}))

	// Unkeyed DeleteRequest literal must remain source-compatible (3 fields unchanged).
	unkeyed := DeleteRequest{"  café / policy  ", " v1 / α ", "  What is the SLA?  "}

	// Reject revision == 0 client-side with zero network calls.
	_, err := c.DeleteIfRevision(ctx, testCacheID, unkeyed, 0)
	var se *Error
	if !errors.As(err, &se) || se.Kind != ErrorInvalidInput {
		t.Fatalf("expected ErrorInvalidInput for revision 0, got %v", err)
	}
	mu.Lock()
	if len(captured) != 0 {
		t.Fatalf("expected 0 network calls for invalid revision, got %d", len(captured))
	}
	mu.Unlock()

	// Unguarded Delete omits if_revision and preserves literal Unicode + whitespace IDs.
	res, err := c.Delete(ctx, testCacheID, unkeyed)
	if err != nil || !res.Deleted {
		t.Fatalf("Delete: res=%+v err=%v", res, err)
	}

	// Guarded DeleteIfRevision sends exact if_revision and returns Deleted=false on stale with no unguarded retry.
	stale, err := c.DeleteIfRevision(ctx, testCacheID, unkeyed, 99)
	if err != nil || stale.Deleted {
		t.Fatalf("DeleteIfRevision stale: res=%+v err=%v", stale, err)
	}

	// Guarded DeleteIfRevision does not retry automatically on 503.
	return503.Store(true)
	_, err = c.DeleteIfRevision(ctx, testCacheID, DeleteRequest{BundleID: "b1", Question: "Q?"}, 3)
	if !errors.As(err, &se) || se.Kind != ErrorUnavailable {
		t.Fatalf("expected ErrorUnavailable on 503, got %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(captured) != 3 {
		t.Fatalf("expected 3 requests total (no retry on stale or 503), got %d", len(captured))
	}
	if _, hasGuard := captured[0]["if_revision"]; hasGuard {
		t.Fatalf("unguarded Delete must omit if_revision, got %+v", captured[0])
	}
	if captured[0]["bundle_id"] != "  café / policy  " || captured[0]["bundle_version"] != " v1 / α " || captured[0]["question"] != "  What is the SLA?  " {
		t.Fatalf("literal IDs altered on unguarded Delete: %+v", captured[0])
	}
	if captured[1]["if_revision"] != float64(99) || captured[1]["bundle_id"] != "  café / policy  " || captured[1]["bundle_version"] != " v1 / α " {
		t.Fatalf("unexpected guarded payload: %+v", captured[1])
	}
	if captured[2]["if_revision"] != float64(3) {
		t.Fatalf("unexpected 503 guarded payload: %+v", captured[2])
	}
}
