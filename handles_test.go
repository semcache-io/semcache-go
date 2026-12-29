package semcache

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestShouldScopeCacheWithPerCacheKeyringAndDefaultTTL(t *testing.T) {
	ctx := context.Background()

	clientKey, _ := GenerateKey()
	cacheKey, _ := GenerateKey()
	clientRing, _ := NewKeyring(clientKey)
	cacheRing, _ := NewKeyring(cacheKey)

	var mu sync.Mutex
	var lastSet map[string]any
	stored := map[string]string{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/caches/" + testCacheID + "/set":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			mu.Lock()
			lastSet = req
			key := req["bundle_id"].(string) + "|" + req["question"].(string)
			stored[key] = req["answer"].(string)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"cache_id": testCacheID, "stored": true, "etag": "e1", "revision": 1})
		case "/v1/caches/" + testCacheID + "/get":
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			key := req["bundle_id"].(string) + "|" + req["question"].(string)
			mu.Lock()
			ans, ok := stored[key]
			mu.Unlock()
			cands := []map[string]any{}
			if ok {
				cands = append(cands, map[string]any{
					"question":    req["question"].(string),
					"answer":      ans,
					"etag":        "e1",
					"revision":    1,
					"probability": 1.0,
					"matched_by":  "exact_text",
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":   testCacheID,
				"encrypted":  true,
				"candidates": cands,
			})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv, WithKeyring(clientRing))

	// Invalid cache handle options.
	if _, err := client.Cache(""); err == nil {
		t.Fatal("expected error for empty cacheID")
	}
	if _, err := client.Cache(testCacheID, WithDefaultTTL(500*time.Millisecond)); err == nil {
		t.Fatal("expected error for sub-second default TTL")
	}
	if _, err := client.Cache(testCacheID, WithDefaultTTL(1500*time.Millisecond)); err == nil {
		t.Fatal("expected error for non-whole-second default TTL")
	}
	if _, err := client.Cache(testCacheID, WithDefaultExpireInSeconds(0)); err == nil {
		t.Fatal("expected error for zero default expire_in_seconds")
	}

	// Cache with its own keyring and 1h default TTL.
	cache, err := client.Cache(testCacheID, WithCacheKeyring(cacheRing), WithDefaultTTL(time.Hour))
	if err != nil {
		t.Fatalf("client.Cache: %v", err)
	}
	if cache.ID() != testCacheID {
		t.Fatalf("cache.ID() = %q", cache.ID())
	}

	// Set without expiry applies default TTL (3600s) and encrypts with cacheRing (NOT clientRing).
	if _, err := cache.Set(ctx, SetRequest{BundleID: "b1", Question: "q1", Answer: "secret-1"}); err != nil {
		t.Fatalf("cache.Set: %v", err)
	}
	if lastSet["expire_in_seconds"] != 3600.0 {
		t.Fatalf("expected default expire_in_seconds=3600, got %+v", lastSet)
	}
	// cache.Get decrypts with cacheRing.
	got, err := cache.Get(ctx, GetRequest{BundleID: "b1", Question: "q1"})
	if err != nil || len(got.Candidates) != 1 || got.Candidates[0].Answer != "secret-1" {
		t.Fatalf("cache.Get with cacheRing failed: res=%+v err=%v", got, err)
	}
	// client.Get (using clientRing) cannot decrypt cacheRing payload, so candidate is skipped.
	gotWrongRing, err := client.Get(ctx, testCacheID, GetRequest{BundleID: "b1", Question: "q1"})
	if err != nil || len(gotWrongRing.Candidates) != 0 {
		t.Fatalf("expected clientRing to skip cacheRing payload, got %+v (err=%v)", gotWrongRing, err)
	}

	// Explicit ExpireAt overrides default TTL without triggering mutual-exclusivity error.
	expAt := time.Date(2027, 5, 1, 0, 0, 0, 0, time.UTC)
	if _, err := cache.Set(ctx, SetRequest{BundleID: "b1", Question: "q-exp", Answer: "v", ExpireAt: &expAt}); err != nil {
		t.Fatalf("cache.Set with ExpireAt: %v", err)
	}
	if lastSet["expire_at"] != "2027-05-01T00:00:00Z" {
		t.Fatalf("expected expire_at, got %+v", lastSet)
	}
	if _, hasSec := lastSet["expire_in_seconds"]; hasSec {
		t.Fatalf("default expire_in_seconds must not be injected when ExpireAt is set: %+v", lastSet)
	}

	// GetOrSet on cache applies default TTL when ProducedAnswer omits expiry.
	out, err := cache.GetOrSet(ctx, GetOrSetRequest{BundleID: "b1", Question: "q-miss"}, func(context.Context) (ProducedAnswer, error) {
		return ProducedAnswer{Answer: "produced-default-ttl"}, nil
	})
	if err != nil || !out.Stored {
		t.Fatalf("cache.GetOrSet: out=%+v err=%v", out, err)
	}
	if lastSet["expire_in_seconds"] != 3600.0 {
		t.Fatalf("expected GetOrSet to apply default TTL 3600s, got %+v", lastSet)
	}

	// WithCacheKeyring(nil) opts out of encryption even when client has a default keyring.
	plainCache, err := client.Cache(testCacheID, WithCacheKeyring(nil), WithDefaultExpireInSeconds(90))
	if err != nil {
		t.Fatalf("plainCache: %v", err)
	}
	if _, err := plainCache.Set(ctx, SetRequest{BundleID: "b1", Question: "q-plain", Answer: "visible-text"}); err != nil {
		t.Fatalf("plainCache.Set: %v", err)
	}
	if lastSet["answer"] != "visible-text" || lastSet["expire_in_seconds"] != 90.0 {
		t.Fatalf("expected plaintext + 90s TTL, got %+v", lastSet)
	}
	if _, hasEnc := lastSet["answer_encrypted"]; hasEnc {
		t.Fatalf("answer_encrypted must be omitted for plaintext cache handle: %+v", lastSet)
	}
}

func TestShouldExerciseScopedBundleHandleAndImmutabilityAndConcurrency(t *testing.T) {
	ctx := context.Background()

	var mu sync.Mutex
	seenReqs := []map[string]any{}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		mu.Lock()
		seenReqs = append(seenReqs, map[string]any{"path": r.URL.Path, "body": req})
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/v1/caches/" + testCacheID + "/get":
			if _, hasThreshold := req["threshold"]; hasThreshold {
				t.Errorf("/get body must never contain threshold: %s", string(body))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "encrypted": false,
				"candidates": []any{}, "reason": "no_entries",
			})
		case "/v1/caches/" + testCacheID + "/set":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "stored": true, "etag": "e-bundle", "revision": 1,
			})
		case "/v1/caches/" + testCacheID + "/delete":
			_ = json.NewEncoder(w).Encode(map[string]any{"cache_id": testCacheID, "deleted": true})
		case "/v1/caches/" + testCacheID + "/delete-bundle":
			_ = json.NewEncoder(w).Encode(map[string]any{"cache_id": testCacheID, "deleted": true})
		case "/v1/caches/" + testCacheID + "/diff":
			if _, hasThreshold := req["threshold"]; hasThreshold {
				t.Errorf("/diff body must never contain threshold: %s", string(body))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "encrypted": false, "question": req["question"],
				"from": map[string]any{"bundle_version": req["from_version"]},
				"to":   map[string]any{"bundle_version": req["to_version"]},
			})
		case "/v1/caches/" + testCacheID + "/entries":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "encrypted": false,
				"items": []map[string]any{
					{"id": "1", "bundle_id": req["bundle_id"], "bundle_version": "v2", "question": "q", "answer_bytes": 2, "etag": "e1", "created_at": "t", "updated_at": "t"},
				},
			})
		case "/v1/caches/" + testCacheID + "/versions":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"bundle_version": "v2", "previous_version": "v1", "first_seen_at": "t2"},
				},
			})
		case "/v1/caches/" + testCacheID + "/bundles":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items": []map[string]any{
					{"bundle_id": "docs/spec.pdf", "created_at": "t1", "version_count": 2, "entry_count": 1},
				},
			})
		}
	}))
	defer srv.Close()

	client := newTestClient(t, srv)
	cache, err := client.Cache(testCacheID, WithDefaultTTL(10*time.Minute))
	if err != nil {
		t.Fatalf("client.Cache: %v", err)
	}

	bBase := cache.Bundle("docs/spec.pdf")
	bV2 := bBase.Version("v2")
	if bBase.BundleVersion() != "" || bV2.BundleVersion() != "v2" {
		t.Fatalf("Version() must return a new immutable handle: base=%q v2=%q", bBase.BundleVersion(), bV2.BundleVersion())
	}
	if bV2.CacheID() != testCacheID || bV2.ID() != "docs/spec.pdf" {
		t.Fatalf("unexpected bundle identity: cache=%q id=%q", bV2.CacheID(), bV2.ID())
	}

	// Bundle.Get with options.
	if _, err := bV2.Get(ctx, "Q?", WithGetK(3), WithGetConsistent(true)); err != nil {
		t.Fatalf("bV2.Get: %v", err)
	}
	// Bundle.Set with options & validation errors.
	if _, err := bV2.Set(ctx, "Q?", "A", WithTTL(2*time.Minute), WithOnlyIfNew()); err != nil {
		t.Fatalf("bV2.Set: %v", err)
	}
	if _, err := bV2.Set(ctx, "Q?", "A", WithIfRevision(0)); err == nil {
		t.Fatal("expected invalid_input for WithIfRevision(0)")
	}
	if _, err := bV2.Set(ctx, "Q?", "A", WithExpireInSeconds(0)); err == nil {
		t.Fatal("expected invalid_input for WithExpireInSeconds(0)")
	}
	if _, err := bV2.Set(ctx, "Q?", "A", WithTTL(500*time.Millisecond)); err == nil {
		t.Fatal("expected invalid_input for sub-second WithTTL")
	}
	var se *Error
	if _, err := bV2.Set(ctx, "Q?", "A", WithTTL(time.Minute), WithExpireAt(time.Now().Add(time.Hour))); !errors.As(err, &se) || se.Kind != ErrorInvalidInput {
		t.Fatalf("expected invalid_input for WithTTL + WithExpireAt, got %v", err)
	}

	// Bundle.GetOrSet.
	out, err := bV2.GetOrSet(ctx, "Q?", func(context.Context) (ProducedAnswer, error) {
		return ProducedAnswer{Answer: "A"}, nil
	}, WithGetOrSetConsistent(true))
	if err != nil || !out.Stored {
		t.Fatalf("bV2.GetOrSet: out=%+v err=%v", out, err)
	}

	// Bundle.Delete & DeleteAll.
	if res, err := bV2.Delete(ctx, "Q?"); err != nil || !res.Deleted {
		t.Fatalf("bV2.Delete: res=%+v err=%v", res, err)
	}
	if res, err := bV2.DeleteAll(ctx); err != nil || !res.Deleted {
		t.Fatalf("bV2.DeleteAll: res=%+v err=%v", res, err)
	}

	// Bundle.Diff.
	if _, err := bV2.Diff(ctx, "v1", "v2", "Q?"); err != nil {
		t.Fatalf("bV2.Diff: %v", err)
	}

	// Bundle.ListEntries scoped to v2 vs WithAllVersions(true).
	if _, err := bV2.ListEntries(ctx, WithIncludeAnswers(true), WithEntriesMatch("Q*"), WithEntriesLimit(10), WithEntriesConsistent(true)); err != nil {
		t.Fatalf("bV2.ListEntries: %v", err)
	}
	lastReq := seenReqs[len(seenReqs)-1]["body"].(map[string]any)
	if lastReq["bundle_id"] != "docs/spec.pdf" || lastReq["bundle_version"] != "v2" {
		t.Fatalf("expected scoped bundle_version=v2, got %+v", lastReq)
	}

	if _, err := bV2.ListEntries(ctx, WithAllVersions(true)); err != nil {
		t.Fatalf("bV2.ListEntries(allVersions): %v", err)
	}
	lastReq = seenReqs[len(seenReqs)-1]["body"].(map[string]any)
	if _, hasVer := lastReq["bundle_version"]; hasVer || lastReq["all_versions"] != true {
		t.Fatalf("WithAllVersions(true) must omit bundle_version, got %+v", lastReq)
	}

	// Bundle.IterEntries, Versions, IterVersions.
	entryCount := 0
	for _, err := range bV2.IterEntries(ctx) {
		if err != nil {
			t.Fatalf("bV2.IterEntries: %v", err)
		}
		entryCount++
	}
	if entryCount != 1 {
		t.Fatalf("expected 1 entry from bV2.IterEntries, got %d", entryCount)
	}

	vPage, err := bV2.Versions(ctx, WithVersionsLimit(5))
	if err != nil || len(vPage.Items) != 1 {
		t.Fatalf("bV2.Versions: page=%+v err=%v", vPage, err)
	}
	verCount := 0
	for _, err := range bV2.IterVersions(ctx) {
		if err != nil {
			t.Fatalf("bV2.IterVersions: %v", err)
		}
		verCount++
	}
	if verCount != 1 {
		t.Fatalf("expected 1 version from bV2.IterVersions, got %d", verCount)
	}

	// Cache delegating list/iter/delete helpers.
	if _, err := cache.ListBundles(ctx, ListBundlesRequest{}); err != nil {
		t.Fatalf("cache.ListBundles: %v", err)
	}
	bundleCount := 0
	for _, err := range cache.IterBundles(ctx, ListBundlesRequest{}) {
		if err != nil {
			t.Fatalf("cache.IterBundles: %v", err)
		}
		bundleCount++
	}
	if bundleCount != 1 {
		t.Fatalf("expected 1 bundle from cache.IterBundles, got %d", bundleCount)
	}
	if _, err := cache.BundleVersions(ctx, VersionsRequest{BundleID: "docs/spec.pdf"}); err != nil {
		t.Fatalf("cache.BundleVersions: %v", err)
	}
	bvCount := 0
	for _, err := range cache.IterBundleVersions(ctx, VersionsRequest{BundleID: "docs/spec.pdf"}) {
		if err != nil {
			t.Fatalf("cache.IterBundleVersions: %v", err)
		}
		bvCount++
	}
	if bvCount != 1 {
		t.Fatalf("expected 1 version from cache.IterBundleVersions, got %d", bvCount)
	}
	if res := cache.DeleteBundles(ctx, []string{"docs/spec.pdf"}, 2); len(res) != 1 || !res[0].Deleted {
		t.Fatalf("cache.DeleteBundles: %+v", res)
	}

	// Concurrent safety smoke test under -race.
	var wg sync.WaitGroup
	for i := range 12 {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			bh := bV2.Version("v2")
			if _, err := bh.Get(ctx, "concurrent?"); err != nil {
				t.Errorf("goroutine %d Get: %v", n, err)
			}
		}(i)
	}
	wg.Wait()
}

func TestCacheAndBundleDeleteIfRevision(t *testing.T) {
	ctx := context.Background()
	var captured []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		captured = append(captured, body)
		deleted := body["if_revision"] != float64(7)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"cache_id": testCacheID, "deleted": deleted})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	cache, err := c.Cache(testCacheID)
	if err != nil {
		t.Fatalf("Cache: %v", err)
	}
	bundle := cache.Bundle("  policy / α  ", " v2 ")

	stale, err := bundle.DeleteIfRevision(ctx, "  Refund window?  ", 7)
	if err != nil || stale.Deleted {
		t.Fatalf("Bundle.DeleteIfRevision stale: res=%+v err=%v", stale, err)
	}
	ok, err := cache.DeleteIfRevision(ctx, DeleteRequest{
		BundleID:      "  policy / α  ",
		BundleVersion: " v2 ",
		Question:      "  Refund window?  ",
	}, 8)
	if err != nil || !ok.Deleted {
		t.Fatalf("Cache.DeleteIfRevision ok: res=%+v err=%v", ok, err)
	}
	if len(captured) != 2 || captured[0]["if_revision"] != float64(7) || captured[1]["if_revision"] != float64(8) {
		t.Fatalf("unexpected captured requests: %+v", captured)
	}
}
