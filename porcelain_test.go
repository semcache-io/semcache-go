package semcache

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestShouldHandleGetOrSetAllOutcomes(t *testing.T) {
	ctx := context.Background()

	t.Run("cache_hit_skips_producer", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/v1/caches/"+testCacheID+"/get" {
				t.Fatalf("unexpected path %s", r.URL.Path)
			}
			body, _ := io.ReadAll(r.Body)
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			if req["k"] != 1.0 {
				t.Errorf("GetOrSet must send k=1, got %#v", req["k"])
			}
			if _, hasThreshold := req["threshold"]; hasThreshold {
				t.Errorf("GetOrSet /get body must never contain threshold: %s", string(body))
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":  testCacheID,
				"encrypted": false,
				"candidates": []map[string]any{
					{
						"question":    "What was Q1 revenue?",
						"answer":      "$42.5M GAAP",
						"etag":        "e1",
						"revision":    3,
						"probability": 0.98,
						"matched_by":  "meaning",
					},
				},
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv)
		producedCalled := false
		out, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{
			BundleID: "docs/q1.pdf",
			Question: "Q1 revenue?",
		}, func(context.Context) (ProducedAnswer, error) {
			producedCalled = true
			return ProducedAnswer{Answer: "should not run"}, nil
		})
		if err != nil {
			t.Fatalf("GetOrSet hit: %v", err)
		}
		if producedCalled {
			t.Fatal("producer must not be called on cache hit")
		}
		if !out.Hit || out.Degraded || out.Stored || out.Answer != "$42.5M GAAP" || out.MatchedQuestion != "What was Q1 revenue?" || out.ETag != "e1" || out.Revision != 3 || out.MatchedBy != MatchedByMeaning {
			t.Fatalf("unexpected hit outcome: %+v", out)
		}
	})

	t.Run("cache_miss_zero_value_produced_answer_is_cacheable_by_default", func(t *testing.T) {
		var setBody map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/v1/caches/" + testCacheID + "/get":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"cache_id":   testCacheID,
					"encrypted":  false,
					"candidates": []any{},
					"reason":     "no_match",
				})
			case "/v1/caches/" + testCacheID + "/set":
				body, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(body, &setBody)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"cache_id": testCacheID,
					"stored":   true,
					"etag":     "e-new",
					"revision": 1,
				})
			}
		}))
		defer srv.Close()

		c := newTestClient(t, srv)
		out, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{
			BundleID:      "docs/q1.pdf",
			BundleVersion: "v1",
			Question:      "Q1 revenue?",
		}, func(context.Context) (ProducedAnswer, error) {
			return ProducedAnswer{Answer: "$42.5M GAAP"}, nil
		})
		if err != nil {
			t.Fatalf("GetOrSet miss: %v", err)
		}
		if out.Hit || out.Degraded || !out.Stored || out.Answer != "$42.5M GAAP" || out.ETag != "e-new" || out.Revision != 1 || out.StoreErr != nil {
			t.Fatalf("unexpected miss+store outcome: %+v", out)
		}
		if setBody["answer"] != "$42.5M GAAP" || setBody["bundle_version"] != "v1" {
			t.Fatalf("unexpected set body: %+v", setBody)
		}
	})

	t.Run("uncacheable_true_skips_set", func(t *testing.T) {
		setCalls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1/caches/"+testCacheID+"/set" {
				setCalls++
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id":   testCacheID,
				"encrypted":  false,
				"candidates": []any{},
				"reason":     "no_entries",
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv)
		out, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b", Question: "q"}, func(context.Context) (ProducedAnswer, error) {
			return ProducedAnswer{Answer: "ephemeral", Uncacheable: true}, nil
		})
		if err != nil {
			t.Fatalf("GetOrSet uncacheable: %v", err)
		}
		if out.Hit || out.Degraded || out.Stored || out.Answer != "ephemeral" || out.StoreErr != nil {
			t.Fatalf("unexpected uncacheable outcome: %+v", out)
		}
		if setCalls != 0 {
			t.Fatalf("Set must not be called when Uncacheable=true, got %d", setCalls)
		}
	})

	t.Run("produced_expire_in_seconds_and_expire_at_forwarded", func(t *testing.T) {
		var lastSet map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1/caches/"+testCacheID+"/get" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"cache_id": testCacheID, "encrypted": false, "candidates": []any{},
				})
				return
			}
			body, _ := io.ReadAll(r.Body)
			lastSet = nil
			_ = json.Unmarshal(body, &lastSet)
			_ = json.NewEncoder(w).Encode(map[string]any{"cache_id": testCacheID, "stored": true, "etag": "e1", "revision": 1})
		}))
		defer srv.Close()

		c := newTestClient(t, srv)

		_, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b", Question: "q1"}, func(context.Context) (ProducedAnswer, error) {
			return ProducedAnswer{Answer: "a1", ExpireInSeconds: 600}, nil
		})
		if err != nil {
			t.Fatalf("GetOrSet ExpireInSeconds: %v", err)
		}
		if lastSet["expire_in_seconds"] != 600.0 {
			t.Fatalf("expected expire_in_seconds=600, got %+v", lastSet)
		}

		expAt := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
		_, err = c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b", Question: "q2"}, func(context.Context) (ProducedAnswer, error) {
			return ProducedAnswer{Answer: "a2", ExpireAt: &expAt}, nil
		})
		if err != nil {
			t.Fatalf("GetOrSet ExpireAt: %v", err)
		}
		if lastSet["expire_at"] != "2027-01-01T00:00:00Z" {
			t.Fatalf("expected expire_at RFC3339, got %+v", lastSet)
		}
		if _, hasSec := lastSet["expire_in_seconds"]; hasSec {
			t.Fatalf("expire_in_seconds must not be set when expire_at is used: %+v", lastSet)
		}
	})

	t.Run("degradable_error_fails_open_and_skips_set", func(t *testing.T) {
		setCalls := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/caches/"+testCacheID+"/set" {
				setCalls++
			}
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "unavailable", "detail": "backend overloaded"})
		}))
		defer srv.Close()

		c := newTestClient(t, srv)
		out, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b", Question: "q"}, func(context.Context) (ProducedAnswer, error) {
			return ProducedAnswer{Answer: "fresh from llm"}, nil
		})
		if err != nil {
			t.Fatalf("GetOrSet degradable should not fail: %v", err)
		}
		if out.Hit || !out.Degraded || out.Stored || out.Answer != "fresh from llm" {
			t.Fatalf("unexpected degraded outcome: %+v", out)
		}
		var se *Error
		if !errors.As(out.DegradeErr, &se) || se.Kind != ErrorUnavailable {
			t.Fatalf("expected DegradeErr=unavailable, got %v", out.DegradeErr)
		}
		if setCalls != 0 {
			t.Fatalf("Set must be skipped when lookup degraded, got %d calls", setCalls)
		}
	})

	t.Run("get_timeout_degrades_when_caller_ctx_active", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		c := newTestClient(t, srv, WithGetTimeout(40*time.Millisecond))
		out, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b", Question: "q"}, func(context.Context) (ProducedAnswer, error) {
			return ProducedAnswer{Answer: "fallback"}, nil
		})
		if err != nil {
			t.Fatalf("GetOrSet getTimeout should degrade: %v", err)
		}
		var se *Error
		if !out.Degraded || out.Answer != "fallback" || !errors.As(out.DegradeErr, &se) || se.Kind != ErrorDeadlineExceeded {
			t.Fatalf("unexpected getTimeout degraded outcome: %+v", out)
		}
	})

	t.Run("non_degradable_errors_401_403_404_421_400_propagate", func(t *testing.T) {
		statuses := []int{
			http.StatusBadRequest,
			http.StatusUnauthorized,
			http.StatusForbidden,
			http.StatusNotFound,
			http.StatusMisdirectedRequest,
		}
		for _, status := range statuses {
			t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/problem+json")
					w.WriteHeader(status)
					_ = json.NewEncoder(w).Encode(map[string]any{
						"kind":   string(statusToKind(status)),
						"detail": "hard failure",
					})
				}))
				defer srv.Close()

				c := newTestClient(t, srv)
				prodCalled := false
				_, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b", Question: "q"}, func(context.Context) (ProducedAnswer, error) {
					prodCalled = true
					return ProducedAnswer{Answer: "nope"}, nil
				})
				var se *Error
				if !errors.As(err, &se) || se.Status != status {
					t.Fatalf("expected status %d *Error, got %v", status, err)
				}
				if prodCalled {
					t.Fatalf("producer must not be called on non-degradable status %d", status)
				}
			})
		}
	})

	t.Run("caller_ctx_cancellation_does_not_degrade", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer func() {
			close(release)
			srv.Close()
		}()

		c := newTestClient(t, srv, WithGetTimeout(5*time.Second))
		cctx, cancel := context.WithTimeout(ctx, 40*time.Millisecond)
		defer cancel()

		prodCalled := false
		_, err := c.GetOrSet(cctx, testCacheID, GetOrSetRequest{BundleID: "b", Question: "q"}, func(context.Context) (ProducedAnswer, error) {
			prodCalled = true
			return ProducedAnswer{Answer: "nope"}, nil
		})
		if err == nil {
			t.Fatal("expected error when caller ctx expires")
		}
		if prodCalled {
			t.Fatal("producer must not be called when caller ctx was canceled")
		}
	})

	t.Run("best_effort_set_error_preserved_in_store_err", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1/caches/"+testCacheID+"/get" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"cache_id": testCacheID, "encrypted": false, "candidates": []any{},
				})
				return
			}
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusInternalServerError)
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "internal", "detail": "write failed"})
		}))
		defer srv.Close()

		c := newTestClient(t, srv)
		out, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b", Question: "q"}, func(context.Context) (ProducedAnswer, error) {
			return ProducedAnswer{Answer: "valuable llm answer"}, nil
		})
		if err != nil {
			t.Fatalf("best-effort Set error must not fail GetOrSet: %v", err)
		}
		if out.Hit || out.Degraded || out.Stored || out.Answer != "valuable llm answer" {
			t.Fatalf("unexpected outcome: %+v", out)
		}
		var se *Error
		if !errors.As(out.StoreErr, &se) || se.Kind != ErrorInternal {
			t.Fatalf("expected StoreErr=internal, got %v", out.StoreErr)
		}
	})

	t.Run("produced_conflicting_expiry_surfaces_store_err_and_preserves_answer", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "encrypted": false, "candidates": []any{},
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv)
		exp := time.Now().Add(time.Hour)
		out, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b", Question: "q"}, func(context.Context) (ProducedAnswer, error) {
			return ProducedAnswer{Answer: "keep me", ExpireInSeconds: 60, ExpireAt: &exp}, nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		var se *Error
		if out.Stored || out.Answer != "keep me" || !errors.As(out.StoreErr, &se) || se.Kind != ErrorInvalidInput {
			t.Fatalf("expected preserved answer with invalid_input StoreErr, got %+v", out)
		}
	})

	t.Run("producer_error_propagates", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID, "encrypted": false, "candidates": []any{},
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv)
		boom := errors.New("upstream llm failure")
		_, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b", Question: "q"}, func(context.Context) (ProducedAnswer, error) {
			return ProducedAnswer{}, boom
		})
		if !errors.Is(err, boom) {
			t.Fatalf("expected producer error %v, got %v", boom, err)
		}
	})
}

func TestShouldAutoPaginateIteratorsWithEarlyBreakAndCursorLoopGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("entries_multi_page_and_early_break", func(t *testing.T) {
		var pagesFetched atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			pagesFetched.Add(1)
			body, _ := io.ReadAll(r.Body)
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			cursor, _ := req["cursor"].(string)

			w.Header().Set("Content-Type", "application/json")
			switch cursor {
			case "":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"cache_id": testCacheID, "encrypted": false, "next_cursor": "p2",
					"items": []map[string]any{
						{"id": "1", "bundle_id": "b", "bundle_version": "v1", "question": "q1", "answer_bytes": 1, "etag": "e1", "created_at": "t", "updated_at": "t"},
						{"id": "2", "bundle_id": "b", "bundle_version": "v1", "question": "q2", "answer_bytes": 1, "etag": "e2", "created_at": "t", "updated_at": "t"},
					},
				})
			case "p2":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"cache_id": testCacheID, "encrypted": false, "next_cursor": "p3",
					"items": []map[string]any{
						{"id": "3", "bundle_id": "b", "bundle_version": "v1", "question": "q3", "answer_bytes": 1, "etag": "e3", "created_at": "t", "updated_at": "t"},
					},
				})
			case "p3":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"cache_id": testCacheID, "encrypted": false, "next_cursor": "",
					"items": []map[string]any{
						{"id": "4", "bundle_id": "b", "bundle_version": "v1", "question": "q4", "answer_bytes": 1, "etag": "e4", "created_at": "t", "updated_at": "t"},
					},
				})
			}
		}))
		defer srv.Close()

		c := newTestClient(t, srv)

		var all []string
		for entry, err := range c.IterEntries(ctx, testCacheID, ListEntriesRequest{}) {
			if err != nil {
				t.Fatalf("IterEntries: %v", err)
			}
			all = append(all, entry.ID)
		}
		if len(all) != 4 || all[0] != "1" || all[3] != "4" {
			t.Fatalf("unexpected entries: %v", all)
		}
		if pagesFetched.Load() != 3 {
			t.Fatalf("expected 3 pages fetched, got %d", pagesFetched.Load())
		}

		// Early break during page 1 must NOT fetch page 2.
		pagesFetched.Store(0)
		var partial []string
		for entry, err := range c.IterEntries(ctx, testCacheID, ListEntriesRequest{}) {
			if err != nil {
				t.Fatalf("IterEntries break: %v", err)
			}
			partial = append(partial, entry.ID)
			if len(partial) == 1 {
				break
			}
		}
		if len(partial) != 1 || pagesFetched.Load() != 1 {
			t.Fatalf("early break failed: partial=%v pagesFetched=%d", partial, pagesFetched.Load())
		}
	})

	t.Run("bundles_and_versions_multi_page", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			var req map[string]any
			_ = json.Unmarshal(body, &req)
			cursor, _ := req["cursor"].(string)
			w.Header().Set("Content-Type", "application/json")

			switch r.URL.Path {
			case "/v1/caches/" + testCacheID + "/bundles":
				if cursor == "" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"items":       []map[string]any{{"bundle_id": "b1", "created_at": "t", "version_count": 1, "entry_count": 2}},
						"next_cursor": "b-p2",
					})
				} else {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"items": []map[string]any{{"bundle_id": "b2", "created_at": "t", "version_count": 3, "entry_count": 4}},
					})
				}
			case "/v1/caches/" + testCacheID + "/versions":
				if cursor == "" {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"items":       []map[string]any{{"bundle_version": "v1", "first_seen_at": "t1"}},
						"next_cursor": "v-p2",
					})
				} else {
					_ = json.NewEncoder(w).Encode(map[string]any{
						"items": []map[string]any{{"bundle_version": "v2", "previous_version": "v1", "first_seen_at": "t2"}},
					})
				}
			}
		}))
		defer srv.Close()

		c := newTestClient(t, srv)

		var bundles []string
		for b, err := range c.IterBundles(ctx, testCacheID, ListBundlesRequest{}) {
			if err != nil {
				t.Fatalf("IterBundles: %v", err)
			}
			bundles = append(bundles, b.BundleID)
		}
		if len(bundles) != 2 || bundles[0] != "b1" || bundles[1] != "b2" {
			t.Fatalf("unexpected bundles: %v", bundles)
		}

		var versions []string
		for v, err := range c.IterBundleVersions(ctx, testCacheID, VersionsRequest{BundleID: "b1"}) {
			if err != nil {
				t.Fatalf("IterBundleVersions: %v", err)
			}
			versions = append(versions, v.BundleVersion)
		}
		if len(versions) != 2 || versions[0] != "v1" || versions[1] != "v2" {
			t.Fatalf("unexpected versions: %v", versions)
		}
	})

	t.Run("repeated_cursor_aborts_cleanly", func(t *testing.T) {
		var calls atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":       []map[string]any{{"bundle_id": "b1", "created_at": "t", "version_count": 1, "entry_count": 1}},
				"next_cursor": "stuck-cursor",
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv)
		var gotErr error
		var count int
		for _, err := range c.IterBundles(ctx, testCacheID, ListBundlesRequest{}) {
			if err != nil {
				gotErr = err
				break
			}
			count++
		}
		if gotErr == nil {
			t.Fatal("expected error on repeated cursor")
		}
		if count != 2 || calls.Load() != 2 {
			t.Fatalf("expected loop guard to trigger on 2nd page repeat: count=%d calls=%d", count, calls.Load())
		}
	})

	t.Run("ctx_canceled_stops_pagination", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"items":       []map[string]any{{"bundle_id": "b1", "created_at": "t", "version_count": 1, "entry_count": 1}},
				"next_cursor": "next-page",
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv)
		var gotErr error
		for _, err := range c.IterBundles(cctx, testCacheID, ListBundlesRequest{}) {
			if err != nil {
				gotErr = err
				break
			}
			cancel()
		}
		if !errors.Is(gotErr, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", gotErr)
		}
	})
}

func TestShouldDeleteBundlesConcurrentlyWithBoundedWorkersAndPartialErrors(t *testing.T) {
	ctx := context.Background()
	const maxConcurrency = 3

	var mu sync.Mutex
	var inFlight, maxInFlight int

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inFlight++
		if inFlight > maxInFlight {
			maxInFlight = inFlight
		}
		mu.Unlock()

		defer func() {
			mu.Lock()
			inFlight--
			mu.Unlock()
		}()

		body, _ := io.ReadAll(r.Body)
		var req map[string]string
		_ = json.Unmarshal(body, &req)
		time.Sleep(15 * time.Millisecond)

		if req["bundle_id"] == "b-fail" {
			w.Header().Set("Content-Type", "application/problem+json")
			w.WriteHeader(http.StatusForbidden)
			_ = json.NewEncoder(w).Encode(map[string]any{"kind": "forbidden", "detail": "denied"})
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"cache_id": testCacheID,
			"deleted":  req["bundle_id"] != "b-missing",
		})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)

	if empty := c.DeleteBundles(ctx, testCacheID, nil, 4); len(empty) != 0 {
		t.Fatalf("expected empty result slice, got %+v", empty)
	}

	ids := []string{"b1", "b2", "b-fail", "b-missing", "b5", "b6", "b7", "b8"}
	results := c.DeleteBundles(ctx, testCacheID, ids, maxConcurrency)

	if len(results) != len(ids) {
		t.Fatalf("results len = %d, want %d", len(results), len(ids))
	}
	if maxInFlight > maxConcurrency {
		t.Fatalf("max in-flight %d exceeded bounded concurrency %d", maxInFlight, maxConcurrency)
	}
	if maxInFlight < 2 {
		t.Fatalf("expected concurrent execution, max in-flight was %d", maxInFlight)
	}

	for i, id := range ids {
		if results[i].BundleID != id {
			t.Fatalf("result[%d].BundleID = %q, want %q (order must be preserved)", i, results[i].BundleID, id)
		}
		switch id {
		case "b-fail":
			var se *Error
			if !errors.As(results[i].Err, &se) || se.Kind != ErrorForbidden {
				t.Fatalf("expected forbidden error for b-fail, got %+v", results[i])
			}
		case "b-missing":
			if results[i].Err != nil || results[i].Deleted {
				t.Fatalf("expected deleted=false err=nil for b-missing, got %+v", results[i])
			}
		default:
			if results[i].Err != nil || !results[i].Deleted {
				t.Fatalf("expected deleted=true err=nil for %s, got %+v", id, results[i])
			}
		}
	}
}

func TestShouldDeduplicateBundleIDsInDeleteBundles(t *testing.T) {
	ctx := context.Background()
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"cache_id": testCacheID, "deleted": true})
	}))
	defer srv.Close()

	c := newTestClient(t, srv)
	res := c.DeleteBundles(ctx, testCacheID, []string{"b2", "b1", "b2", "b3", "b1"}, 4)
	if len(res) != 3 || res[0].BundleID != "b2" || res[1].BundleID != "b1" || res[2].BundleID != "b3" {
		t.Fatalf("unexpected dedup results: %+v", res)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 HTTP calls for 3 unique bundles, got %d", calls.Load())
	}
}

func TestShouldHandleSDK02SDK03SDK04SDK10SDK14InGetOrSet(t *testing.T) {
	ctx := context.Background()
	var mode atomic.Value
	mode.Store("miss")
	var getCalls, setCalls atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cur := mode.Load().(string)
		if strings.HasSuffix(r.URL.Path, "/get") {
			getCalls.Add(1)
			switch cur {
			case "500":
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"kind": "internal", "detail": "boom"})
			case "bad_json":
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("not-json{"))
			case "encrypted_no_key":
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"cache_id": testCacheID, "encrypted": true, "candidates": []any{}})
			default:
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"cache_id": testCacheID, "encrypted": false, "candidates": []any{}, "reason": "no_entries"})
			}
			return
		}
		setCalls.Add(1)
		if cur == "slow_set" {
			time.Sleep(200 * time.Millisecond)
		}
		if cur == "503_set" {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"cache_id": testCacheID, "stored": true, "etag": "e1", "revision": 1})
	}))
	defer srv.Close()

	c := newTestClient(t, srv,
		WithCallTimeout(5*time.Second),
		WithGetTimeout(60*time.Millisecond),
		WithRetryPolicy(RetryPolicy{MaxAttempts: 3, InitialBackoff: 5 * time.Millisecond, MaxBackoff: 10 * time.Millisecond}),
	)

	// SDK-02: > 4096 runes skips cache completely; 4096 4-byte emoji runes hits cache.
	out, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{
		BundleID: "b1",
		Question: strings.Repeat("a", MaxQuestionChars+1),
	}, func(context.Context) (ProducedAnswer, error) {
		return ProducedAnswer{Answer: "live"}, nil
	})
	if err != nil || out.Answer != "live" || out.Stored || getCalls.Load() != 0 || setCalls.Load() != 0 {
		t.Fatalf("long question must skip cache: out=%+v err=%v gets=%d sets=%d", out, err, getCalls.Load(), setCalls.Load())
	}

	outEmoji, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{
		BundleID: "b1",
		Question: strings.Repeat("😀", MaxQuestionChars),
	}, func(context.Context) (ProducedAnswer, error) {
		return ProducedAnswer{Answer: "stored"}, nil
	})
	if err != nil || !outEmoji.Stored || getCalls.Load() != 1 || setCalls.Load() != 1 {
		t.Fatalf("4096 emoji runes should hit cache: out=%+v err=%v gets=%d sets=%d", outEmoji, err, getCalls.Load(), setCalls.Load())
	}

	// SDK-10: Blank answer skips /set.
	setsBefore := setCalls.Load()
	blankOut, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b1", Question: "blank?"}, func(context.Context) (ProducedAnswer, error) {
		return ProducedAnswer{Answer: "   \n\t "}, nil
	})
	if err != nil || blankOut.Stored || blankOut.StoreErr != nil || setCalls.Load() != setsBefore {
		t.Fatalf("blank answer must skip /set: out=%+v err=%v", blankOut, err)
	}

	// SDK-04: HTTP 500 and malformed 200 JSON degrade cleanly.
	for _, m := range []string{"500", "bad_json"} {
		mode.Store(m)
		res, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b1", Question: "degrade?"}, func(context.Context) (ProducedAnswer, error) {
			return ProducedAnswer{Answer: "fallback"}, nil
		})
		if err != nil || !res.Degraded || res.Answer != "fallback" {
			t.Fatalf("mode %s must degrade: res=%+v err=%v", m, res, err)
		}
	}

	// SDK-03: Encrypted cache without keyring fails fast without calling produce.
	mode.Store("encrypted_no_key")
	prodCalled := false
	_, err = c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b1", Question: "secret?"}, func(context.Context) (ProducedAnswer, error) {
		prodCalled = true
		return ProducedAnswer{Answer: "never"}, nil
	})
	var se *Error
	if !errors.As(err, &se) || se.Kind != ErrorInvalidInput || prodCalled {
		t.Fatalf("expected fail-closed invalid_input without calling produce: err=%v prodCalled=%v", err, prodCalled)
	}

	// SDK-14: Best-effort /set is bounded by getTimeout (60ms, not 5s) and never retried on 503.
	mode.Store("slow_set")
	start := time.Now()
	slowOut, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b1", Question: "slow?"}, func(context.Context) (ProducedAnswer, error) {
		return ProducedAnswer{Answer: "fast-out"}, nil
	})
	if err != nil || slowOut.Stored || slowOut.Answer != "fast-out" || time.Since(start) > 500*time.Millisecond {
		t.Fatalf("slow /set must bound to getTimeout: out=%+v err=%v elapsed=%s", slowOut, err, time.Since(start))
	}
	se = nil
	if !errors.As(slowOut.StoreErr, &se) || se.Kind != ErrorDeadlineExceeded {
		t.Fatalf("expected deadline_exceeded StoreErr, got %v", slowOut.StoreErr)
	}

	mode.Store("503_set")
	setsBefore = setCalls.Load()
	out503, err := c.GetOrSet(ctx, testCacheID, GetOrSetRequest{BundleID: "b1", Question: "no-retry?"}, func(context.Context) (ProducedAnswer, error) {
		return ProducedAnswer{Answer: "ok"}, nil
	})
	if err != nil || setCalls.Load() != setsBefore+1 {
		t.Fatalf("best-effort /set must not retry on 503: err=%v calls=%d", err, setCalls.Load()-setsBefore)
	}
	se = nil
	if !errors.As(out503.StoreErr, &se) || se.Kind != ErrorUnavailable {
		t.Fatalf("expected unavailable StoreErr, got %v", out503.StoreErr)
	}
}
