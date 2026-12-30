package semcache

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestShouldRejectNonObject2xxJsonBodies(t *testing.T) {
	for _, body := range []string{"null", "  null\n", "[]", `"ok"`, ""} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(body))
		}))
		client := newTestClient(t, srv)
		_, err := client.Get(context.Background(), testCacheID, GetRequest{
			BundleID: "faq",
			Question: "What is Semcache?",
		})
		srv.Close()
		if err == nil {
			t.Fatalf("body %q: expected decode error, got nil", body)
		}
		var apiErr *Error
		if !errors.As(err, &apiErr) || apiErr.Kind != ErrorInternal {
			t.Fatalf("body %q: expected ErrorInternal, got %v", body, err)
		}
	}
}
