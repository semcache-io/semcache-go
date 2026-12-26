package semcache

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestShouldRetryOn429And503AndTransientNetworkErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("retries_503_then_succeeds", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			if n < 3 {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"kind":   "unavailable",
					"detail": "temporarily unavailable",
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"global_endpoint": "https://api.semcache.io",
				"regions":         []any{},
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv, WithRetryPolicy(RetryPolicy{
			MaxAttempts:    3,
			InitialBackoff: 5 * time.Millisecond,
			MaxBackoff:     20 * time.Millisecond,
		}))
		res, err := c.ListRegions(ctx)
		if err != nil {
			t.Fatalf("ListRegions: %v", err)
		}
		if res.GlobalEndpoint != "https://api.semcache.io" {
			t.Fatalf("unexpected response: %+v", res)
		}
		if got := attempts.Load(); got != 3 {
			t.Fatalf("attempts = %d, want 3", got)
		}
	})

	t.Run("honors_integer_retry_after_on_429", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			if n == 1 {
				w.Header().Set("Retry-After", "0")
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"kind":   "rate_limited",
					"detail": "slow down",
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID,
				"deleted":  true,
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv, WithRetryPolicy(RetryPolicy{
			MaxAttempts:    3,
			InitialBackoff: 500 * time.Millisecond,
			MaxBackoff:     1 * time.Second,
		}))
		start := time.Now()
		res, err := c.DeleteBundle(ctx, testCacheID, "b1")
		elapsed := time.Since(start)
		if err != nil || !res.Deleted {
			t.Fatalf("DeleteBundle: res=%+v err=%v", res, err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
		if elapsed > 250*time.Millisecond {
			t.Fatalf("Retry-After: 0 should retry promptly, took %s", elapsed)
		}
	})

	t.Run("honors_http_date_retry_after", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := attempts.Add(1)
			if n == 1 {
				// Past HTTP-date should wait 0 and retry promptly.
				w.Header().Set("Retry-After", time.Now().UTC().Add(-2*time.Second).Format(http.TimeFormat))
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID,
				"deleted":  true,
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv, WithRetryPolicy(RetryPolicy{
			MaxAttempts:    2,
			InitialBackoff: 500 * time.Millisecond,
			MaxBackoff:     time.Second,
		}))
		res, err := c.DeleteBundle(ctx, testCacheID, "b1")
		if err != nil || !res.Deleted {
			t.Fatalf("DeleteBundle: res=%+v err=%v", res, err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
	})

	t.Run("honors_json_retry_after_ms", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				w.Header().Set("Content-Type", "application/problem+json")
				w.WriteHeader(http.StatusTooManyRequests)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"kind":           "rate_limited",
					"detail":         "quota hit",
					"retry_after_ms": 15,
				})
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID,
				"deleted":  true,
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv, WithRetryPolicy(RetryPolicy{
			MaxAttempts:    2,
			InitialBackoff: 500 * time.Millisecond,
			MaxBackoff:     time.Second,
		}))
		start := time.Now()
		res, err := c.DeleteBundle(ctx, testCacheID, "b1")
		elapsed := time.Since(start)
		if err != nil || !res.Deleted {
			t.Fatalf("DeleteBundle: res=%+v err=%v", res, err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
		if elapsed < 10*time.Millisecond || elapsed > 300*time.Millisecond {
			t.Fatalf("expected retry wait ~15ms, took %s", elapsed)
		}
	})

	t.Run("does_not_retry_504_408_or_500_and_maps_422_to_invalid_input", func(t *testing.T) {
		cases := []struct {
			status     int
			kind       ErrorKind
			degradable bool
		}{
			{http.StatusGatewayTimeout, ErrorDeadlineExceeded, true},
			{http.StatusRequestTimeout, ErrorDeadlineExceeded, true},
			{http.StatusInternalServerError, ErrorInternal, true},
			{http.StatusUnprocessableEntity, ErrorInvalidInput, false},
		}
		for _, tc := range cases {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(tc.status)
			}))

			c := newTestClient(t, srv, WithRetryPolicy(RetryPolicy{
				MaxAttempts:    3,
				InitialBackoff: 5 * time.Millisecond,
				MaxBackoff:     10 * time.Millisecond,
			}))
			_, err := c.Set(ctx, testCacheID, SetRequest{BundleID: "b", Question: "q", Answer: "a"})
			srv.Close()

			var se *Error
			if !errors.As(err, &se) {
				t.Fatalf("status %d: expected *Error, got %v", tc.status, err)
			}
			if se.Kind != tc.kind || se.Status != tc.status {
				t.Fatalf("status %d: got kind=%s status=%d, want kind=%s", tc.status, se.Kind, se.Status, tc.kind)
			}
			if se.IsRetryable() {
				t.Fatalf("status %d: IsRetryable() = true, want false", tc.status)
			}
			if se.IsDegradable() != tc.degradable {
				t.Fatalf("status %d: IsDegradable() = %v, want %v", tc.status, se.IsDegradable(), tc.degradable)
			}
			if attempts.Load() != 1 {
				t.Fatalf("status %d: attempts = %d, want 1", tc.status, attempts.Load())
			}
		}
	})

	t.Run("sends_stable_idempotency_key_across_mutation_retries", func(t *testing.T) {
		var mu sync.Mutex
		seen := map[string][]string{}
		var failNext atomic.Bool

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			key := r.Header.Get("Idempotency-Key")
			mu.Lock()
			seen[r.URL.Path] = append(seen[r.URL.Path], key)
			mu.Unlock()

			if failNext.Swap(false) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Path == "/v1/caches/"+testCacheID+"/set" {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"cache_id": testCacheID,
					"stored":   true,
					"etag":     "e1",
					"revision": 1,
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID,
				"deleted":  true,
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv, WithRetryPolicy(RetryPolicy{
			MaxAttempts:    3,
			InitialBackoff: 5 * time.Millisecond,
			MaxBackoff:     10 * time.Millisecond,
		}))

		failNext.Store(true)
		if _, err := c.Set(ctx, testCacheID, SetRequest{BundleID: "b", Question: "q1", Answer: "a1"}); err != nil {
			t.Fatalf("Set #1: %v", err)
		}
		if _, err := c.Set(ctx, testCacheID, SetRequest{BundleID: "b", Question: "q2", Answer: "a2"}); err != nil {
			t.Fatalf("Set #2: %v", err)
		}
		failNext.Store(true)
		if _, err := c.Delete(ctx, testCacheID, DeleteRequest{BundleID: "b", Question: "q1"}); err != nil {
			t.Fatalf("Delete: %v", err)
		}
		failNext.Store(true)
		if _, err := c.DeleteBundle(ctx, testCacheID, "b"); err != nil {
			t.Fatalf("DeleteBundle: %v", err)
		}

		setKeys := seen["/v1/caches/"+testCacheID+"/set"]
		if len(setKeys) != 3 || setKeys[0] == "" || setKeys[0] != setKeys[1] || setKeys[2] == "" || setKeys[2] == setKeys[0] {
			t.Fatalf("unexpected Set Idempotency-Key sequence: %#v", setKeys)
		}
		delKeys := seen["/v1/caches/"+testCacheID+"/delete"]
		if len(delKeys) != 2 || delKeys[0] == "" || delKeys[0] != delKeys[1] {
			t.Fatalf("unexpected Delete Idempotency-Key sequence: %#v", delKeys)
		}
		delBundleKeys := seen["/v1/caches/"+testCacheID+"/delete-bundle"]
		if len(delBundleKeys) != 2 || delBundleKeys[0] == "" || delBundleKeys[0] != delBundleKeys[1] {
			t.Fatalf("unexpected DeleteBundle Idempotency-Key sequence: %#v", delBundleKeys)
		}
	})

	t.Run("retries_transient_network_drop", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if attempts.Add(1) == 1 {
				hj, ok := w.(http.Hijacker)
				if ok {
					conn, _, err := hj.Hijack()
					if err == nil {
						_ = conn.Close()
						return
					}
				}
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"cache_id": testCacheID,
				"deleted":  true,
			})
		}))
		defer srv.Close()

		c := newTestClient(t, srv, WithRetryPolicy(RetryPolicy{
			MaxAttempts:    2,
			InitialBackoff: 5 * time.Millisecond,
			MaxBackoff:     10 * time.Millisecond,
		}))
		res, err := c.DeleteBundle(ctx, testCacheID, "b1")
		if err != nil || !res.Deleted {
			t.Fatalf("DeleteBundle after network drop: res=%+v err=%v", res, err)
		}
		if attempts.Load() != 2 {
			t.Fatalf("attempts = %d, want 2", attempts.Load())
		}
	})
}

func TestShouldRespectDeadlineCapAndContextCancellationDuringRetry(t *testing.T) {
	t.Run("retry_after_exceeding_call_timeout_returns_immediately", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Retry-After", "60")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		c := newTestClient(t, srv,
			WithCallTimeout(150*time.Millisecond),
			WithRetryPolicy(RetryPolicy{MaxAttempts: 3, InitialBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond}),
		)
		start := time.Now()
		_, err := c.ListRegions(context.Background())
		elapsed := time.Since(start)

		var se *Error
		if !errors.As(err, &se) || se.Kind != ErrorRateLimited || !se.HasRetryAfter || se.RetryAfter != 60*time.Second {
			t.Fatalf("expected 429 with RetryAfter=60s, got %+v", err)
		}
		if attempts.Load() != 1 {
			t.Fatalf("expected 1 attempt when Retry-After exceeds deadline, got %d", attempts.Load())
		}
		if elapsed > 120*time.Millisecond {
			t.Fatalf("should fail fast without sleeping past deadline, took %s", elapsed)
		}
	})

	t.Run("ctx_cancellation_aborts_backoff_sleep", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.Header().Set("Retry-After", "5")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		c := newTestClient(t, srv,
			WithCallTimeout(10*time.Second),
			WithRetryPolicy(RetryPolicy{MaxAttempts: 3, InitialBackoff: time.Second, MaxBackoff: 2 * time.Second}),
		)
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
		defer cancel()

		start := time.Now()
		_, err := c.ListRegions(ctx)
		elapsed := time.Since(start)

		if err == nil {
			t.Fatal("expected error on canceled context")
		}
		if attempts.Load() != 1 {
			t.Fatalf("expected 1 attempt, got %d", attempts.Load())
		}
		if elapsed > 300*time.Millisecond {
			t.Fatalf("expected prompt return on context timeout, took %s", elapsed)
		}
	})

	t.Run("ctx_canceled_before_call_makes_zero_requests", func(t *testing.T) {
		var attempts atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			attempts.Add(1)
			w.WriteHeader(http.StatusOK)
		}))
		defer srv.Close()

		c := newTestClient(t, srv)
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		_, err := c.ListRegions(ctx)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if attempts.Load() != 0 {
			t.Fatalf("expected 0 attempts, got %d", attempts.Load())
		}
	})
}

func TestShouldNeverRetryConditionalWrites(t *testing.T) {
	cases := []struct {
		name string
		req  SetRequest
	}{
		{"only_if_new", SetRequest{BundleID: "b", Question: "q", Answer: "a", OnlyIfNew: true}},
		{"if_match", SetRequest{BundleID: "b", Question: "q", Answer: "a", IfMatch: "etag-1"}},
		{"if_revision", SetRequest{BundleID: "b", Question: "q", Answer: "a", IfRevision: Ptr(uint64(3))}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				w.WriteHeader(http.StatusServiceUnavailable)
			}))
			defer srv.Close()

			c := newTestClient(t, srv, WithRetryPolicy(RetryPolicy{
				MaxAttempts:    4,
				InitialBackoff: 5 * time.Millisecond,
				MaxBackoff:     10 * time.Millisecond,
			}))
			_, err := c.Set(context.Background(), testCacheID, tc.req)
			var se *Error
			if !errors.As(err, &se) || se.Kind != ErrorUnavailable {
				t.Fatalf("expected unavailable *Error, got %v", err)
			}
			if got := attempts.Load(); got != 1 {
				t.Fatalf("conditional Set %s must never retry: attempts = %d, want 1", tc.name, got)
			}
		})
	}
}

func TestShouldRejectRedirectsWithoutLeakingBearerToken(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetHits.Add(1)
		t.Errorf("redirect target must never be called (Authorization=%q)", r.Header.Get("Authorization"))
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	var originHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		http.Redirect(w, r, target.URL+"/steal", http.StatusFound)
	}))
	defer origin.Close()

	c := newTestClient(t, origin, WithRetryPolicy(RetryPolicy{
		MaxAttempts:    3,
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     10 * time.Millisecond,
	}))
	_, err := c.ListRegions(context.Background())

	var se *Error
	if !errors.As(err, &se) || se.Status != http.StatusFound {
		t.Fatalf("expected 302 *Error, got %v", err)
	}
	if targetHits.Load() != 0 {
		t.Fatalf("redirect target was hit %d times", targetHits.Load())
	}
	if originHits.Load() != 1 {
		t.Fatalf("redirect must not be retried, originHits = %d", originHits.Load())
	}
}

func TestShouldParseRetryAfterFormats(t *testing.T) {
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

	if d, ok := parseRetryAfter("5", now); !ok || d != 5*time.Second {
		t.Fatalf("parseRetryAfter(5) = (%v, %v)", d, ok)
	}
	if d, ok := parseRetryAfter("0", now); !ok || d != 0 {
		t.Fatalf("parseRetryAfter(0) = (%v, %v)", d, ok)
	}
	if d, ok := parseRetryAfter("999999999999999999999999", now); !ok || d <= 0 {
		t.Fatalf("parseRetryAfter(huge) = (%v, %v)", d, ok)
	}
	futureDate := now.Add(12 * time.Second).Format(http.TimeFormat)
	if d, ok := parseRetryAfter(futureDate, now); !ok || d != 12*time.Second {
		t.Fatalf("parseRetryAfter(futureDate) = (%v, %v)", d, ok)
	}
	pastDate := now.Add(-10 * time.Second).Format(http.TimeFormat)
	if d, ok := parseRetryAfter(pastDate, now); !ok || d != 0 {
		t.Fatalf("parseRetryAfter(pastDate) = (%v, %v)", d, ok)
	}
	for _, bad := range []string{"", "   ", "-5", "not-a-date"} {
		if _, ok := parseRetryAfter(bad, now); ok {
			t.Fatalf("expected parseRetryAfter(%q) to return ok=false", bad)
		}
	}
}
