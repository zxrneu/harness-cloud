package httputil

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// Common machine-readable error codes returned by /cloud-api/v1/* endpoints.
const (
	ErrCodeInvalidJSON            = "INVALID_JSON"
	ErrCodeInvalidRequest         = "INVALID_REQUEST"
	ErrCodeUnauthorized           = "UNAUTHORIZED"
	ErrCodeForbidden              = "FORBIDDEN"
	ErrCodeCSRFBlocked            = "CSRF_BLOCKED"
	ErrCodePasswordChangeRequired = "PASSWORD_CHANGE_REQUIRED"
	ErrCodeNotFound               = "NOT_FOUND"
	ErrCodeConflict               = "CONFLICT"
	ErrCodeMaintenanceInProgress  = "MAINTENANCE_IN_PROGRESS"
	ErrCodeDiskQuotaExceeded      = "DISK_QUOTA_EXCEEDED"
	ErrCodeRateLimited            = "RATE_LIMITED"
	ErrCodePiUnavailable          = "PI_UNAVAILABLE"
	ErrCodeSuperAgentUnavailable  = "SUPERAGENT_UNAVAILABLE"
	ErrCodeServiceUnavailable     = "SERVICE_UNAVAILABLE"
	ErrCodeMethodNotAllowed       = "METHOD_NOT_ALLOWED"
	ErrCodeInternalError          = "INTERNAL_ERROR"
)

// APIError is the standard JSON error envelope returned by /cloud-api/v1/* endpoints.
type APIError struct {
	Code  string `json:"code"`
	Error string `json:"error"`
}

// WriteJSON writes body as UTF-8 JSON with Cache-Control: no-store and the given HTTP status.
func WriteJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// WriteAPIError writes a standardized JSON error payload {"code": ..., "error": ...}
// with Cache-Control: no-store and the given HTTP status.
func WriteAPIError(w http.ResponseWriter, status int, code, message string) {
	if code == "" {
		code = ErrCodeInternalError
	}
	WriteJSON(w, status, APIError{
		Code:  code,
		Error: message,
	})
}

// DecodeJSON limits r.Body to maxBytes (when > 0) via http.MaxBytesReader, JSON-decodes a single
// value into dst, and rejects any trailing tokens or garbage after the first JSON value.
func DecodeJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) error {
	if r == nil || r.Body == nil {
		return io.EOF
	}
	if maxBytes > 0 {
		r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return err
		}
		return errors.New("unexpected trailing JSON token")
	}
	return nil
}

// DecodeOptionalJSON decodes an optional JSON request body limited to maxBytes.
// A nil, empty, or whitespace-only body returns (false, nil).
func DecodeOptionalJSON(w http.ResponseWriter, r *http.Request, maxBytes int64, dst any) (bool, error) {
	if r == nil || r.Body == nil {
		return false, nil
	}
	err := DecodeJSON(w, r, maxBytes, dst)
	if errors.Is(err, io.EOF) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
