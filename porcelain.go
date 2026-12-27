package semcache

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"unicode/utf8"
)

// GetOrSet performs a fail-open read-through lookup using k=1 and the client's
// getTimeout.
//
// On a cache hit, produce is not called and the matched answer is returned.
// On a degradable lookup error while ctx is still active, produce is called,
// the write-back is skipped, and GetOrSetOutcome is returned with Degraded=true
// and DegradeErr set. Non-degradable errors (e.g. 400, 401, 403, 404, 421) and
// caller context cancellations are returned directly.
// On a cache miss, produce is invoked; unless ProducedAnswer.Uncacheable is
// true, the answer is stored best-effort. Any *Error from the store call is
// returned via GetOrSetOutcome.StoreErr with Stored=false so the produced
// answer is preserved.
func (c *Client) GetOrSet(
	ctx context.Context,
	cacheID string,
	req GetOrSetRequest,
	produce func(context.Context) (ProducedAnswer, error),
) (GetOrSetOutcome, error) {
	return c.getOrSetWithConfig(ctx, cacheID, req, c.keyring, 0, produce)
}

func (c *Client) getOrSetWithConfig(
	ctx context.Context,
	cacheID string,
	req GetOrSetRequest,
	keyring *Keyring,
	defaultExpireInSeconds uint64,
	produce func(context.Context) (ProducedAnswer, error),
) (GetOrSetOutcome, error) {
	if ctx == nil {
		return GetOrSetOutcome{}, invalidInputError("context must not be nil")
	}
	if produce == nil {
		return GetOrSetOutcome{}, invalidInputError("produce callback must not be nil")
	}
	if err := validateCacheID(cacheID); err != nil {
		return GetOrSetOutcome{}, err
	}
	if err := validateUTF8Field("bundle_id", req.BundleID); err != nil {
		return GetOrSetOutcome{}, err
	}
	if err := validateUTF8Field("bundle_version", req.BundleVersion); err != nil {
		return GetOrSetOutcome{}, err
	}
	if err := validateUTF8Field("question", req.Question); err != nil {
		return GetOrSetOutcome{}, err
	}
	if err := validateDocumentsUTF8(req.Documents); err != nil {
		return GetOrSetOutcome{}, err
	}

	sanitizedQuestion := SanitizeQuestion(req.Question)
	if utf8.RuneCountInString(sanitizedQuestion) > MaxQuestionChars {
		produced, prodErr := produce(ctx)
		if prodErr != nil {
			return GetOrSetOutcome{}, prodErr
		}
		return GetOrSetOutcome{
			Hit:      false,
			Degraded: false,
			Stored:   false,
			Answer:   produced.Answer,
		}, nil
	}

	var degradeErr error
	res, err := c.getWithConfig(ctx, cacheID, GetRequest{
		BundleID:         req.BundleID,
		BundleVersion:    req.BundleVersion,
		Question:         sanitizedQuestion,
		K:                1,
		Consistent:       req.Consistent,
		BypassGoldenLock: req.BypassGoldenLock,
	}, keyring, c.getTimeout)
	if err == nil {
		if len(res.Candidates) > 0 {
			best := res.Candidates[0]
			return GetOrSetOutcome{
				Hit:             true,
				Degraded:        false,
				Stored:          false,
				Answer:          best.Answer,
				MatchedQuestion: best.Question,
				ETag:            best.ETag,
				Revision:        best.Revision,
				Probability:     best.Probability,
				MatchedBy:       best.MatchedBy,
			}, nil
		}
	} else {
		if ctx.Err() != nil {
			return GetOrSetOutcome{}, err
		}
		var se *Error
		if !errors.As(err, &se) || !se.IsDegradable() {
			return GetOrSetOutcome{}, err
		}
		degradeErr = err
	}

	produced, prodErr := produce(ctx)
	if prodErr != nil {
		return GetOrSetOutcome{}, prodErr
	}

	if degradeErr != nil {
		return GetOrSetOutcome{
			Hit:        false,
			Degraded:   true,
			Stored:     false,
			Answer:     produced.Answer,
			DegradeErr: degradeErr,
		}, nil
	}

	if produced.Uncacheable || strings.TrimSpace(produced.Answer) == "" {
		return GetOrSetOutcome{
			Hit:      false,
			Degraded: false,
			Stored:   false,
			Answer:   produced.Answer,
		}, nil
	}

	expireInSeconds := produced.ExpireInSeconds
	expireAt := produced.ExpireAt
	if expireInSeconds == 0 && expireAt == nil && defaultExpireInSeconds > 0 {
		expireInSeconds = defaultExpireInSeconds
	}

	setRes, setErr := c.setWithOptions(ctx, cacheID, SetRequest{
		BundleID:        req.BundleID,
		BundleVersion:   req.BundleVersion,
		Question:        sanitizedQuestion,
		Answer:          produced.Answer,
		ExpireInSeconds: expireInSeconds,
		ExpireAt:        expireAt,
		Provenance:      produced.Provenance,
		Documents:       req.Documents,
	}, keyring, c.getTimeout, false)
	if setErr != nil {
		var se *Error
		if errors.As(setErr, &se) {
			return GetOrSetOutcome{
				Hit:      false,
				Degraded: false,
				Stored:   false,
				Answer:   produced.Answer,
				StoreErr: setErr,
			}, nil
		}
		return GetOrSetOutcome{}, setErr
	}

	return GetOrSetOutcome{
		Hit:      false,
		Degraded: false,
		Stored:   setRes.Stored,
		Answer:   produced.Answer,
		ETag:     setRes.ETag,
		Revision: setRes.Revision,
	}, nil
}

// IterEntries returns a Go 1.24 iterator that automatically walks cursor pages
// returned by POST /v1/caches/{cache_id}/entries. Iteration stops immediately
// on early loop break, context cancellation, API error, or a repeated cursor.
func (c *Client) IterEntries(ctx context.Context, cacheID string, req ListEntriesRequest) iter.Seq2[EntryRecord, error] {
	return c.iterEntriesWithConfig(ctx, cacheID, req, c.keyring)
}

func (c *Client) iterEntriesWithConfig(
	ctx context.Context,
	cacheID string,
	req ListEntriesRequest,
	keyring *Keyring,
) iter.Seq2[EntryRecord, error] {
	return paginateSeq(ctx, req.Cursor, func(cursor string) ([]EntryRecord, string, error) {
		pageReq := req
		pageReq.Cursor = cursor
		page, err := c.listEntriesWithConfig(ctx, cacheID, pageReq, keyring)
		if err != nil {
			return nil, "", err
		}
		return page.Items, page.NextCursor, nil
	})
}

// IterBundles returns a Go 1.24 iterator that automatically walks cursor pages
// returned by POST /v1/caches/{cache_id}/bundles.
func (c *Client) IterBundles(ctx context.Context, cacheID string, req ListBundlesRequest) iter.Seq2[BundleSummaryRecord, error] {
	return paginateSeq(ctx, req.Cursor, func(cursor string) ([]BundleSummaryRecord, string, error) {
		pageReq := req
		pageReq.Cursor = cursor
		page, err := c.ListBundles(ctx, cacheID, pageReq)
		if err != nil {
			return nil, "", err
		}
		return page.Items, page.NextCursor, nil
	})
}

// IterBundleVersions returns a Go 1.24 iterator that automatically walks cursor
// pages returned by POST /v1/caches/{cache_id}/versions.
func (c *Client) IterBundleVersions(ctx context.Context, cacheID string, req VersionsRequest) iter.Seq2[BundleVersionRecord, error] {
	return paginateSeq(ctx, req.Cursor, func(cursor string) ([]BundleVersionRecord, string, error) {
		pageReq := req
		pageReq.Cursor = cursor
		page, err := c.BundleVersions(ctx, cacheID, pageReq)
		if err != nil {
			return nil, "", err
		}
		return page.Items, page.NextCursor, nil
	})
}

func paginateSeq[T any](
	ctx context.Context,
	initialCursor string,
	fetch func(cursor string) ([]T, string, error),
) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		var zero T
		if ctx == nil {
			yield(zero, invalidInputError("context must not be nil"))
			return
		}
		cursor := initialCursor
		seenCursors := make(map[string]struct{})
		if cursor != "" {
			seenCursors[cursor] = struct{}{}
		}

		for {
			if err := ctx.Err(); err != nil {
				yield(zero, &Error{
					Kind:   ErrorDeadlineExceeded,
					Status: http.StatusGatewayTimeout,
					Detail: fmt.Sprintf("pagination canceled: %v", err),
					Cause:  err,
				})
				return
			}

			items, nextCursor, err := fetch(cursor)
			if err != nil {
				yield(zero, err)
				return
			}

			for _, item := range items {
				if !yield(item, nil) {
					return
				}
			}

			if nextCursor == "" {
				return
			}
			if _, repeated := seenCursors[nextCursor]; repeated {
				yield(zero, &Error{
					Kind:   ErrorInternal,
					Status: http.StatusInternalServerError,
					Detail: fmt.Sprintf("pagination aborted: repeated cursor %q", nextCursor),
				})
				return
			}
			seenCursors[nextCursor] = struct{}{}
			cursor = nextCursor
		}
	}
}

// DeleteBundles deletes multiple bundles concurrently using a bounded worker
// pool (default concurrency 8 when concurrency <= 0). Duplicate bundle IDs are
// deduplicated while preserving first-seen order; individual errors are
// recorded in DeleteBundlesResult.Err.
func (c *Client) DeleteBundles(
	ctx context.Context,
	cacheID string,
	bundleIDs []string,
	concurrency int,
) []DeleteBundlesResult {
	if len(bundleIDs) == 0 {
		return []DeleteBundlesResult{}
	}
	seen := make(map[string]struct{}, len(bundleIDs))
	unique := make([]string, 0, len(bundleIDs))
	for _, id := range bundleIDs {
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if concurrency <= 0 {
		concurrency = defaultDeleteWorkers
	}
	workers := concurrency
	if workers > len(unique) {
		workers = len(unique)
	}

	results := make([]DeleteBundlesResult, len(unique))
	var next atomic.Int64
	var wg sync.WaitGroup
	wg.Add(workers)

	for range workers {
		go func() {
			defer wg.Done()
			for {
				idx := int(next.Add(1) - 1)
				if idx >= len(unique) {
					return
				}
				bid := unique[idx]
				res, err := c.DeleteBundle(ctx, cacheID, bid)
				if err != nil {
					results[idx] = DeleteBundlesResult{
						BundleID: bid,
						Err:      err,
					}
					continue
				}
				results[idx] = DeleteBundlesResult{
					BundleID: bid,
					Deleted:  res.Deleted,
				}
			}
		}()
	}

	wg.Wait()
	return results
}
