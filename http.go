package semcache

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"time"
)

func newIdempotencyKey() string {
	var b [16]byte
	_, _ = crand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

const (
	maxSuccessBodyBytes = 64 << 20 // 64 MiB
	maxErrorBodyBytes   = 1 << 20  // 1 MiB
	userAgent           = "semcache-go/" + Version
)

var errResponseTooLarge = errors.New("response body exceeded maximum allowed size")

func computeBackoff(attempt int, policy RetryPolicy, retryAfter time.Duration, hasRetryAfter bool) time.Duration {
	if hasRetryAfter {
		if retryAfter < 0 {
			return 0
		}
		return retryAfter
	}
	if policy.InitialBackoff <= 0 || policy.MaxBackoff <= 0 {
		return 0
	}
	capDur := policy.InitialBackoff
	for i := 1; i < attempt && capDur < policy.MaxBackoff; i++ {
		if capDur > policy.MaxBackoff/2 {
			capDur = policy.MaxBackoff
			break
		}
		capDur *= 2
	}
	if capDur > policy.MaxBackoff {
		capDur = policy.MaxBackoff
	}
	if capDur <= 0 {
		return 0
	}
	// Full jitter over [0, capDur].
	return time.Duration(rand.Int64N(int64(capDur) + 1))
}

func isTimeoutError(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

func (c *Client) doJSON(
	ctx context.Context,
	method string,
	path string,
	reqBody any,
	out any,
	retryable bool,
	timeout time.Duration,
) error {
	return c.doJSONForCache(ctx, "", method, path, reqBody, out, retryable, "", timeout)
}

func (c *Client) doJSONForCache(
	ctx context.Context,
	cacheID string,
	method string,
	path string,
	reqBody any,
	out any,
	retryable bool,
	idempotencyKey string,
	timeout time.Duration,
) error {
	if ctx == nil {
		return invalidInputError("context must not be nil")
	}

	var payload []byte
	if reqBody != nil {
		var err error
		payload, err = json.Marshal(reqBody)
		if err != nil {
			return &Error{
				Kind:   ErrorInvalidInput,
				Status: http.StatusBadRequest,
				Detail: fmt.Sprintf("marshal request body: %v", err),
				Cause:  err,
			}
		}
	}

	activeBaseURL := c.baseURL
	if c.followRegionRedirects && cacheID != "" {
		if cached, ok := c.lookupRegionEndpoint(cacheID); ok {
			activeBaseURL = cached
		}
	}
	followedRegionRedirect := false

	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}

	callCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()

	maxAttempts := 1
	if retryable {
		maxAttempts = c.retry.MaxAttempts
	}

	for attempt := 1; attempt <= maxAttempts; {
		if err := ctx.Err(); err != nil {
			return &Error{
				Kind:   ErrorDeadlineExceeded,
				Status: http.StatusGatewayTimeout,
				Detail: fmt.Sprintf("request canceled by caller: %v", err),
				Cause:  err,
			}
		}
		if time.Until(deadline) <= 0 {
			return &Error{
				Kind:   ErrorDeadlineExceeded,
				Status: http.StatusGatewayTimeout,
				Detail: "request deadline exceeded",
				Cause:  context.DeadlineExceeded,
			}
		}

		var bodyReader io.Reader
		if payload != nil {
			bodyReader = bytes.NewReader(payload)
		}
		httpReq, err := http.NewRequestWithContext(callCtx, method, activeBaseURL+path, bodyReader)
		if err != nil {
			return &Error{
				Kind:   ErrorInvalidInput,
				Status: http.StatusBadRequest,
				Detail: fmt.Sprintf("build HTTP request: %v", err),
				Cause:  err,
			}
		}
		httpReq.Header.Set("Accept", "application/json")
		httpReq.Header.Set("User-Agent", userAgent)
		if payload != nil {
			httpReq.Header.Set("Content-Type", "application/json")
		}
		if c.apiKey != "" {
			httpReq.Header.Set("Authorization", "Bearer "+c.apiKey)
		}
		if idempotencyKey != "" {
			httpReq.Header.Set("Idempotency-Key", idempotencyKey)
		}

		var apiErr *Error
		resp, doErr := c.httpClient.Do(httpReq)
		if doErr != nil {
			if cerr := ctx.Err(); cerr != nil {
				return &Error{
					Kind:   ErrorDeadlineExceeded,
					Status: http.StatusGatewayTimeout,
					Detail: fmt.Sprintf("request canceled by caller: %v", cerr),
					Cause:  cerr,
				}
			}
			if callCtx.Err() != nil || isTimeoutError(doErr) {
				apiErr = &Error{
					Kind:   ErrorDeadlineExceeded,
					Status: http.StatusGatewayTimeout,
					Detail: fmt.Sprintf("request timed out: %v", doErr),
					Cause:  doErr,
				}
			} else {
				apiErr = &Error{
					Kind:   ErrorUnavailable,
					Status: http.StatusServiceUnavailable,
					Detail: fmt.Sprintf("HTTP transport error: %v", doErr),
					Cause:  doErr,
				}
			}
		} else {
			status := resp.StatusCode
			var bodyBytes []byte
			var readErr error
			if status >= 200 && status < 300 {
				bodyBytes, readErr = readBoundedBody(resp.Body, maxSuccessBodyBytes)
			} else {
				// Cap non-2xx reads without failing on truncation so huge proxy/WAF
				// error bodies preserve the true HTTP status instead of turning into 503.
				bodyBytes, readErr = io.ReadAll(io.LimitReader(resp.Body, maxErrorBodyBytes))
			}
			_ = resp.Body.Close()

			if readErr != nil && (status >= 200 && status < 300 || ctx.Err() != nil) {
				if cerr := ctx.Err(); cerr != nil {
					return &Error{
						Kind:   ErrorDeadlineExceeded,
						Status: http.StatusGatewayTimeout,
						Detail: fmt.Sprintf("request canceled by caller: %v", cerr),
						Cause:  cerr,
					}
				}
				if errors.Is(readErr, errResponseTooLarge) {
					return &Error{
						Kind:      ErrorInternal,
						Status:    status,
						Detail:    fmt.Sprintf("response body exceeded %d byte limit", maxSuccessBodyBytes),
						RequestID: resp.Header.Get("X-Request-Id"),
						Cause:     readErr,
					}
				}
				if callCtx.Err() != nil || isTimeoutError(readErr) {
					apiErr = &Error{
						Kind:   ErrorDeadlineExceeded,
						Status: http.StatusGatewayTimeout,
						Detail: fmt.Sprintf("read response body timed out: %v", readErr),
						Cause:  readErr,
					}
				} else {
					apiErr = &Error{
						Kind:   ErrorUnavailable,
						Status: http.StatusServiceUnavailable,
						Detail: fmt.Sprintf("read response body: %v", readErr),
						Cause:  readErr,
					}
				}
			} else if status >= 200 && status < 300 {
				if out != nil {
					trimmed := bytes.TrimSpace(bodyBytes)
					if len(trimmed) == 0 || trimmed[0] != '{' {
						return &Error{
							Kind:      ErrorInternal,
							Status:    status,
							Detail:    "decode response JSON: expected JSON object body",
							RequestID: resp.Header.Get("X-Request-Id"),
						}
					}
					if err := json.Unmarshal(trimmed, out); err != nil {
						return &Error{
							Kind:      ErrorInternal,
							Status:    status,
							Detail:    fmt.Sprintf("decode response JSON: %v", err),
							RequestID: resp.Header.Get("X-Request-Id"),
							Cause:     err,
						}
					}
				}
				return nil
			} else if status >= 300 && status < 400 {
				return &Error{
					Kind:      ErrorInternal,
					Status:    status,
					Detail:    fmt.Sprintf("unexpected HTTP redirect (status %d); redirects are disabled", status),
					RequestID: resp.Header.Get("X-Request-Id"),
				}
			} else {
				if readErr != nil {
					bodyBytes = nil
				}
				apiErr = decodeErrorResponse(status, resp.Header, bodyBytes, time.Now())
			}
		}

		if apiErr.Kind == ErrorWrongRegion && c.followRegionRedirects && cacheID != "" {
			if !followedRegionRedirect && apiErr.Endpoint != "" {
				if trusted, ok := resolveTrustedRedirectEndpoint(apiErr.Endpoint, c.baseURL); ok && trusted != activeBaseURL {
					followedRegionRedirect = true
					activeBaseURL = trusted
					c.rememberRegionEndpoint(cacheID, trusted)
					continue
				}
			}
			c.forgetRegionEndpoint(cacheID)
			return apiErr
		}

		if attempt >= maxAttempts || !retryable || !apiErr.IsRetryable() {
			return apiErr
		}

		wait := computeBackoff(attempt, c.retry, apiErr.RetryAfter, apiErr.HasRetryAfter)
		remaining := time.Until(deadline)
		if remaining <= 0 || (wait > 0 && wait >= remaining) {
			return apiErr
		}
		if wait > 0 {
			timer := time.NewTimer(wait)
			select {
			case <-timer.C:
			case <-callCtx.Done():
				timer.Stop()
				if cerr := ctx.Err(); cerr != nil {
					return &Error{
						Kind:   ErrorDeadlineExceeded,
						Status: http.StatusGatewayTimeout,
						Detail: fmt.Sprintf("request canceled by caller: %v", cerr),
						Cause:  cerr,
					}
				}
				return apiErr
			}
		}
		attempt++
	}

	return &Error{
		Kind:   ErrorInternal,
		Status: http.StatusInternalServerError,
		Detail: "retry loop exhausted",
	}
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	lr := io.LimitReader(r, limit+1)
	data, err := io.ReadAll(lr)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w (%d bytes)", errResponseTooLarge, limit)
	}
	return data, nil
}
