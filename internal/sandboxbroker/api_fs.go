package sandboxbroker

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/zxrneu/harness-cloud/internal/httputil"
)

const maxFSWriteBodyBytes int64 = 64 << 20 // 64 MiB per FS write call

type fsJSONPayload struct {
	LeaseID       string `json:"leaseId,omitempty"`
	TenantID      string `json:"tenantId,omitempty"`
	Op            string `json:"op,omitempty"`
	Path          string `json:"path,omitempty"`
	Dest          string `json:"dest,omitempty"`
	Content       string `json:"content,omitempty"`
	ContentBase64 string `json:"contentBase64,omitempty"`
	HasContent    bool   `json:"-"`
	Recursive     *bool  `json:"recursive,omitempty"`
	CreateParents *bool  `json:"createParents,omitempty"`
	Overwrite     *bool  `json:"overwrite,omitempty"`
	IfAbsent      *bool  `json:"ifAbsent,omitempty"`
	IfVersion     string `json:"ifVersion,omitempty"`
}

func parseBoolQuery(raw string, defaultVal bool) bool {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return defaultVal
	}
	return trimmed == "1" || strings.EqualFold(trimmed, "true") || strings.EqualFold(trimmed, "yes")
}

func (b *Broker) handleFS(w http.ResponseWriter, r *http.Request, authedTenantID string) {
	switch r.Method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
	default:
		httputil.WriteAPIError(w, http.StatusMethodNotAllowed, httputil.ErrCodeMethodNotAllowed, "method not allowed")
		return
	}

	q := r.URL.Query()
	if _, ok := authorizeTenantParam(w, authedTenantID, q.Get("tenantId")); !ok {
		return
	}

	leaseID := strings.TrimSpace(q.Get("leaseId"))
	opStr := strings.ToLower(strings.TrimSpace(q.Get("op")))
	targetPath := strings.TrimSpace(q.Get("path"))
	destPath := strings.TrimSpace(q.Get("dest"))
	if destPath == "" {
		destPath = strings.TrimSpace(q.Get("to"))
	}

	createParents := parseBoolQuery(q.Get("createParents"), true)
	recursiveDefault := opStr == string(FSOpMkdir)
	recursive := parseBoolQuery(q.Get("recursive"), recursiveDefault)
	overwrite := parseBoolQuery(q.Get("overwrite"), true)
	ifAbsent := parseBoolQuery(q.Get("ifAbsent"), false)
	ifVersion := strings.TrimSpace(q.Get("ifVersion"))

	var contentBytes []byte
	ct := strings.ToLower(strings.TrimSpace(r.Header.Get("Content-Type")))
	isJSONBody := strings.HasPrefix(ct, "application/json")

	if (r.Method == http.MethodPost || r.Method == http.MethodPut || r.Method == http.MethodDelete) && r.Body != nil {
		if isJSONBody {
			r.Body = http.MaxBytesReader(w, r.Body, maxFSWriteBodyBytes)
			rawBody, err := io.ReadAll(r.Body)
			if err != nil {
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					httputil.WriteAPIError(w, http.StatusRequestEntityTooLarge, httputil.ErrCodeInvalidRequest, "fs payload exceeds maximum size")
					return
				}
				httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "failed to read json body")
				return
			}
			if len(strings.TrimSpace(string(rawBody))) > 0 {
				var rawMap map[string]json.RawMessage
				if err := json.Unmarshal(rawBody, &rawMap); err != nil {
					httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
					return
				}
				var payload fsJSONPayload
				if err := json.Unmarshal(rawBody, &payload); err != nil {
					httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
					return
				}
				if _, ok := authorizeTenantParam(w, authedTenantID, payload.TenantID); !ok {
					return
				}
				if leaseID == "" {
					leaseID = strings.TrimSpace(payload.LeaseID)
				}
				if opStr == "" {
					opStr = strings.ToLower(strings.TrimSpace(payload.Op))
				}
				if targetPath == "" {
					targetPath = strings.TrimSpace(payload.Path)
				}
				if destPath == "" {
					destPath = strings.TrimSpace(payload.Dest)
				}
				if payload.CreateParents != nil {
					createParents = *payload.CreateParents
				}
				if payload.Recursive != nil {
					recursive = *payload.Recursive
				}
				if payload.Overwrite != nil {
					overwrite = *payload.Overwrite
				}
				if payload.IfAbsent != nil {
					ifAbsent = *payload.IfAbsent
				}
				if ifVersion == "" {
					ifVersion = strings.TrimSpace(payload.IfVersion)
				}
				if _, hasB64 := rawMap["contentBase64"]; hasB64 && payload.ContentBase64 != "" {
					decoded, dErr := base64.StdEncoding.DecodeString(payload.ContentBase64)
					if dErr != nil {
						httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "invalid contentBase64")
						return
					}
					contentBytes = decoded
				} else if _, hasText := rawMap["content"]; hasText {
					contentBytes = []byte(payload.Content)
				}
			}
		} else if opStr == string(FSOpWrite) || (opStr == "" && (r.Method == http.MethodPost || r.Method == http.MethodPut)) {
			r.Body = http.MaxBytesReader(w, r.Body, maxFSWriteBodyBytes)
			rawData, err := io.ReadAll(r.Body)
			if err != nil {
				var maxErr *http.MaxBytesError
				if errors.As(err, &maxErr) {
					httputil.WriteAPIError(w, http.StatusRequestEntityTooLarge, httputil.ErrCodeInvalidRequest, "fs write exceeds maximum size")
					return
				}
				httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "failed to read request body")
				return
			}
			contentBytes = rawData
		}
	}

	if opStr == "" {
		switch r.Method {
		case http.MethodDelete:
			opStr = string(FSOpRemove)
		case http.MethodPost, http.MethodPut:
			opStr = string(FSOpWrite)
		default:
			opStr = string(FSOpRead)
		}
	}

	op := FSOp(opStr)
	switch op {
	case FSOpStat, FSOpLstat, FSOpList, FSOpRead, FSOpWrite, FSOpMkdir, FSOpRemove, FSOpMove:
	default:
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, fmt.Sprintf("unsupported fs op %q", opStr))
		return
	}

	var offset, length, maxBytes int64
	if rawOff := strings.TrimSpace(q.Get("offset")); rawOff != "" {
		parsed, err := strconv.ParseInt(rawOff, 10, 64)
		if err != nil || parsed < 0 {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "invalid offset")
			return
		}
		offset = parsed
	}
	if rawLen := strings.TrimSpace(q.Get("length")); rawLen != "" {
		parsed, err := strconv.ParseInt(rawLen, 10, 64)
		if err != nil || parsed <= 0 {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "invalid length")
			return
		}
		length = parsed
	}
	if rawMax := strings.TrimSpace(q.Get("maxBytes")); rawMax != "" {
		parsed, err := strconv.ParseInt(rawMax, 10, 64)
		if err != nil || parsed <= 0 {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "invalid maxBytes")
			return
		}
		maxBytes = parsed
	}

	res, err := b.FS(r.Context(), authedTenantID, leaseID, BackendFSRequest{
		Op:            op,
		Path:          targetPath,
		DestPath:      destPath,
		Content:       contentBytes,
		Offset:        offset,
		Length:        length,
		MaxBytes:      maxBytes,
		CreateParents: createParents,
		Recursive:     recursive,
		Overwrite:     overwrite,
		IfAbsent:      ifAbsent,
		IfVersion:     ifVersion,
	})
	if err != nil {
		writeBrokerError(w, err)
		return
	}

	switch op {
	case FSOpStat, FSOpLstat, FSOpWrite, FSOpMkdir, FSOpMove:
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"ok":    true,
			"entry": res.Entry,
		})
	case FSOpList:
		entries := res.Entries
		if entries == nil {
			entries = make([]FSEntryMetadata, 0)
		}
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"path":    targetPath,
			"entries": entries,
		})
	case FSOpRemove:
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"deleted": true,
		})
	case FSOpRead:
		if strings.EqualFold(strings.TrimSpace(q.Get("format")), "json") {
			httputil.WriteJSON(w, http.StatusOK, map[string]any{
				"entry":         res.Entry,
				"content":       string(res.Content),
				"contentBase64": base64.StdEncoding.EncodeToString(res.Content),
			})
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if res.Entry != nil {
			w.Header().Set("X-DSH-FS-Version", res.Entry.Version)
			w.Header().Set("X-DSH-FS-Size", strconv.FormatInt(res.Entry.Size, 10))
		}
		w.Header().Set("Content-Length", strconv.Itoa(len(res.Content)))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(res.Content)
	}
}
