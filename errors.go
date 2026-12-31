package semcache

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ErrorKind classifies errors returned by the Semcache API or client transport.
type ErrorKind string

const (
	ErrorInvalidInput     ErrorKind = "invalid_input"
	ErrorUnauthorized     ErrorKind = "unauthorized"
	ErrorForbidden        ErrorKind = "forbidden"
	ErrorNotFound         ErrorKind = "not_found"
	ErrorMethodNotAllowed ErrorKind = "method_not_allowed"
	ErrorConflict         ErrorKind = "conflict"
	ErrorPayloadTooLarge  ErrorKind = "payload_too_large"
	ErrorWrongRegion      ErrorKind = "wrong_region"
	ErrorRateLimited      ErrorKind = "rate_limited"
	ErrorUnavailable      ErrorKind = "unavailable"
	ErrorDeadlineExceeded ErrorKind = "deadline_exceeded"
	ErrorInternal         ErrorKind = "internal"
)

// FieldError describes a per-field validation failure attached to an
// ErrorInvalidInput response.
type FieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// Error is the structured error returned by Semcache API calls.
// Callers can inspect it using errors.As.
type Error struct {
	Kind          ErrorKind
	Code          string
	Status        int
	Detail        string
	Fields        []FieldError
	RequestID     string
	RetryAfter    time.Duration
	HasRetryAfter bool
	Region        string
	Endpoint      string
	Cause         error
}

// Error implements the error interface.
func (e *Error) Error() string {
	if e == nil {
		return "<nil>"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "semcache: %s (status=%d): %s", e.Kind, e.Status, e.Detail)
	if e.Code != "" {
		fmt.Fprintf(&b, " [code=%s]", e.Code)
	}
	if e.Region != "" || e.Endpoint != "" {
		fmt.Fprintf(&b, " [region=%s endpoint=%s]", e.Region, e.Endpoint)
	}
	if e.RequestID != "" {
		fmt.Fprintf(&b, " [request_id=%s]", e.RequestID)
	}
	return b.String()
}

// Unwrap returns the underlying transport or context error, if any.
func (e *Error) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Cause
}

// IsRetryable reports whether the error represents a transient condition safe
// to retry on idempotent requests.
func (e *Error) IsRetryable() bool {
	if e == nil {
		return false
	}
	switch e.Kind {
	case ErrorUnavailable, ErrorRateLimited:
		return true
	default:
		return false
	}
}

// IsDegradable reports whether GetOrSet should fail open and invoke the
// producer callback on a lookup failure.
func (e *Error) IsDegradable() bool {
	if e == nil {
		return false
	}
	switch e.Kind {
	case ErrorUnavailable, ErrorRateLimited, ErrorDeadlineExceeded, ErrorInternal:
		return true
	default:
		return false
	}
}

func statusToKind(status int) ErrorKind {
	switch status {
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		return ErrorInvalidInput
	case http.StatusUnauthorized:
		return ErrorUnauthorized
	case http.StatusForbidden:
		return ErrorForbidden
	case http.StatusNotFound:
		return ErrorNotFound
	case http.StatusMethodNotAllowed:
		return ErrorMethodNotAllowed
	case http.StatusRequestTimeout:
		return ErrorDeadlineExceeded
	case http.StatusConflict:
		return ErrorConflict
	case http.StatusRequestEntityTooLarge:
		return ErrorPayloadTooLarge
	case http.StatusMisdirectedRequest:
		return ErrorWrongRegion
	case http.StatusTooManyRequests:
		return ErrorRateLimited
	case http.StatusBadGateway, http.StatusServiceUnavailable:
		return ErrorUnavailable
	case http.StatusGatewayTimeout:
		return ErrorDeadlineExceeded
	default:
		return ErrorInternal
	}
}

func invalidInputError(detail string, fields ...FieldError) *Error {
	return &Error{
		Kind:   ErrorInvalidInput,
		Status: http.StatusBadRequest,
		Detail: detail,
		Fields: fields,
	}
}

// parseRetryAfter parses an HTTP Retry-After header value (either non-negative
// integer seconds or an HTTP-date) relative to now.
func parseRetryAfter(raw string, now time.Time) (time.Duration, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, false
	}
	if isAllASCIIUnsignedDigits(trimmed) {
		secs, err := strconv.ParseUint(trimmed, 10, 64)
		if err != nil {
			// Overflow on huge digit string: clamp to max positive duration.
			return time.Duration(math.MaxInt64), true
		}
		const maxSecs = uint64(math.MaxInt64 / int64(time.Second))
		if secs > maxSecs {
			return time.Duration(math.MaxInt64), true
		}
		return time.Duration(secs) * time.Second, true
	}
	t, err := http.ParseTime(trimmed)
	if err != nil {
		return 0, false
	}
	d := t.Sub(now)
	if d < 0 {
		d = 0
	}
	return d, true
}

func isAllASCIIUnsignedDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

type wireProblem struct {
	Kind         string          `json:"kind"`
	Code         string          `json:"code"`
	Title        string          `json:"title"`
	Detail       string          `json:"detail"`
	Fields       json.RawMessage `json:"fields"`
	RequestID    string          `json:"request_id"`
	RetryAfterMS *int64          `json:"retry_after_ms"`
	Region       string          `json:"region"`
	Endpoint     string          `json:"endpoint"`
}

func decodeFieldErrors(raw json.RawMessage) []FieldError {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	var list []FieldError
	if err := json.Unmarshal(raw, &list); err == nil {
		out := make([]FieldError, 0, len(list))
		for _, f := range list {
			if f.Field != "" || f.Message != "" {
				out = append(out, f)
			}
		}
		if len(out) == 0 {
			return nil
		}
		return out
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err == nil && len(m) > 0 {
		keys := make([]string, 0, len(m))
		for k := range m {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make([]FieldError, 0, len(keys))
		for _, k := range keys {
			out = append(out, FieldError{Field: k, Message: fmt.Sprint(m[k])})
		}
		return out
	}
	return nil
}

func isKnownErrorKind(kind ErrorKind) bool {
	switch kind {
	case ErrorInvalidInput,
		ErrorUnauthorized,
		ErrorForbidden,
		ErrorNotFound,
		ErrorMethodNotAllowed,
		ErrorConflict,
		ErrorPayloadTooLarge,
		ErrorWrongRegion,
		ErrorRateLimited,
		ErrorUnavailable,
		ErrorDeadlineExceeded,
		ErrorInternal:
		return true
	default:
		return false
	}
}

func decodeErrorResponse(status int, header http.Header, body []byte, now time.Time) *Error {
	retryAfter, hasRetryAfter := parseRetryAfter(header.Get("Retry-After"), now)
	reqID := strings.TrimSpace(header.Get("X-Request-Id"))
	contentType := strings.ToLower(header.Get("Content-Type"))

	if strings.Contains(contentType, "json") && len(body) > 0 {
		var p wireProblem
		if err := json.Unmarshal(body, &p); err == nil {
			kind := statusToKind(status)
			if candidate := ErrorKind(p.Kind); isKnownErrorKind(candidate) {
				kind = candidate
			}
			detail := p.Detail
			if detail == "" {
				detail = p.Title
			}
			if detail == "" {
				detail = fmt.Sprintf("HTTP %d error", status)
			}
			if p.RequestID != "" {
				reqID = p.RequestID
			}
			if p.RetryAfterMS != nil && *p.RetryAfterMS >= 0 {
				const maxMS = math.MaxInt64 / int64(time.Millisecond)
				if *p.RetryAfterMS > maxMS {
					retryAfter = time.Duration(math.MaxInt64)
				} else {
					retryAfter = time.Duration(*p.RetryAfterMS) * time.Millisecond
				}
				hasRetryAfter = true
			}
			return &Error{
				Kind:          kind,
				Code:          p.Code,
				Status:        status,
				Detail:        detail,
				Fields:        decodeFieldErrors(p.Fields),
				RequestID:     reqID,
				RetryAfter:    retryAfter,
				HasRetryAfter: hasRetryAfter,
				Region:        p.Region,
				Endpoint:      p.Endpoint,
			}
		}
	}

	return &Error{
		Kind:          statusToKind(status),
		Status:        status,
		Detail:        fmt.Sprintf("HTTP %d error", status),
		RequestID:     reqID,
		RetryAfter:    retryAfter,
		HasRetryAfter: hasRetryAfter,
	}
}
