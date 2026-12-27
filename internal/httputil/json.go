package httputil

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
)

// WriteJSON writes body as UTF-8 JSON with Cache-Control: no-store and the given HTTP status.
func WriteJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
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
