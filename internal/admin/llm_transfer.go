package admin

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/zxrneu/harness-cloud/internal/httputil"
	"github.com/zxrneu/harness-cloud/internal/store"
)

const llmExportSchemaVersion = 1

// LLMExportProvider is the portable JSON representation of one unified LLM provider,
// including plaintext upstream APIKey for cross-environment migration.
type LLMExportProvider struct {
	ProviderID     string               `json:"providerId"`
	DisplayName    string               `json:"displayName"`
	Protocol       string               `json:"protocol"`
	BaseURL        string               `json:"baseUrl"`
	APIKey         string               `json:"apiKey"`
	Models         []store.LLMModelSpec `json:"models"`
	Enabled        bool                 `json:"enabled"`
	IsDefault      bool                 `json:"isDefault"`
	DefaultModelID string               `json:"defaultModelId,omitempty"`
}

// LLMExportDocument is the versioned JSON envelope for exporting/importing unified LLM catalogs.
type LLMExportDocument struct {
	SchemaVersion int                 `json:"schemaVersion"`
	ExportedAt    time.Time           `json:"exportedAt"`
	Providers     []LLMExportProvider `json:"providers"`
}

type llmExportRequest struct {
	ProviderID string `json:"providerId,omitempty"`
}

type llmImportRequest struct {
	Mode          string              `json:"mode,omitempty"` // "merge" (default) | "replace"
	DryRun        bool                `json:"dryRun,omitempty"`
	SchemaVersion int                 `json:"schemaVersion,omitempty"`
	Providers     []LLMExportProvider `json:"providers"`
}

// ImportValidationError describes one global (Index == -1) or per-provider validation error.
type ImportValidationError struct {
	Index      int    `json:"index"`
	ProviderID string `json:"providerId,omitempty"`
	Message    string `json:"message"`
}

// LLMImportSummary summarizes what an import preview or commit creates, updates, deletes, and warns about.
type LLMImportSummary struct {
	Created          []string `json:"created"`
	Updated          []string `json:"updated"`
	Deleted          []string `json:"deleted"`
	Warnings         []string `json:"warnings"`
	RunningInstances int      `json:"runningInstances"`
}

func normalizeLLMModel(m store.LLMModelSpec) (store.LLMModelSpec, error) {
	mid := strings.TrimSpace(m.ID)
	if mid == "" {
		return store.LLMModelSpec{}, errors.New("model id is required")
	}

	cleanInputs := make([]string, 0, len(m.Input))
	seenIn := make(map[string]bool, 2)
	for _, in := range m.Input {
		norm := strings.ToLower(strings.TrimSpace(in))
		if allowedInputs[norm] && !seenIn[norm] {
			seenIn[norm] = true
			cleanInputs = append(cleanInputs, norm)
		}
	}
	if len(cleanInputs) == 0 {
		cleanInputs = []string{"text"}
	}

	var cleanReasoning map[string]string
	if len(m.ReasoningEfforts) > 0 {
		cleanReasoning = make(map[string]string, len(m.ReasoningEfforts))
		hasNonOff := false
		for rawLvl, rawVal := range m.ReasoningEfforts {
			lvl := strings.ToLower(strings.TrimSpace(rawLvl))
			if !allowedReasoningLevels[lvl] {
				return store.LLMModelSpec{}, fmt.Errorf("unsupported reasoning level %q on model %q", rawLvl, mid)
			}
			val := strings.TrimSpace(rawVal)
			if lvl != "off" {
				if val == "" {
					val = lvl
				}
				hasNonOff = true
			}
			cleanReasoning[lvl] = val
		}
		if !hasNonOff {
			return store.LLMModelSpec{}, fmt.Errorf("model %q reasoningEfforts must include at least one level besides off", mid)
		}
	}

	if m.ContextWindow < 0 {
		return store.LLMModelSpec{}, fmt.Errorf("model %q contextWindow cannot be negative", mid)
	}
	if m.MaxTokens < 0 {
		return store.LLMModelSpec{}, fmt.Errorf("model %q maxTokens cannot be negative", mid)
	}

	return store.LLMModelSpec{
		ID:               mid,
		Name:             strings.TrimSpace(m.Name),
		ContextWindow:    m.ContextWindow,
		MaxTokens:        m.MaxTokens,
		Input:            cleanInputs,
		ReasoningEfforts: cleanReasoning,
	}, nil
}

// validateAndNormalizeProvider validates and normalizes a single provider payload shared by PUT and batch import.
func validateAndNormalizeProvider(providerID string, req upsertProviderRequest) (store.LLMProviderRecord, error) {
	id := strings.TrimSpace(providerID)
	if !providerIDPattern.MatchString(id) {
		return store.LLMProviderRecord{}, fmt.Errorf("invalid providerId %q: must match ^[a-z0-9][a-z0-9_-]{0,62}$", providerID)
	}
	if !allowedProtocols[req.Protocol] {
		return store.LLMProviderRecord{}, errors.New("unsupported protocol: must be openai-completions, openai-responses, anthropic-messages, or google-generative-ai")
	}
	rawBaseURL := strings.TrimSpace(req.BaseURL)
	parsedURL, err := url.Parse(rawBaseURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Hostname() == "" {
		return store.LLMProviderRecord{}, errors.New("baseUrl must be a valid http:// or https:// URL")
	}

	cleanModels := make([]store.LLMModelSpec, 0, len(req.Models))
	seen := make(map[string]struct{}, len(req.Models))
	for _, m := range req.Models {
		mid := strings.TrimSpace(m.ID)
		if mid == "" {
			continue
		}
		if _, dup := seen[mid]; dup {
			return store.LLMProviderRecord{}, fmt.Errorf("duplicate model id %q", mid)
		}
		seen[mid] = struct{}{}

		spec, err := normalizeLLMModel(m)
		if err != nil {
			return store.LLMProviderRecord{}, err
		}
		cleanModels = append(cleanModels, spec)
	}
	if len(cleanModels) == 0 {
		return store.LLMProviderRecord{}, errors.New("at least one model id is required")
	}

	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		displayName = id
	}
	defaultModelID := strings.TrimSpace(req.DefaultModelID)
	if defaultModelID != "" {
		if _, ok := seen[defaultModelID]; !ok {
			return store.LLMProviderRecord{}, fmt.Errorf("defaultModelId %q is not in models list", defaultModelID)
		}
	}

	return store.LLMProviderRecord{
		ProviderID:     id,
		DisplayName:    displayName,
		Protocol:       req.Protocol,
		BaseURL:        strings.TrimRight(rawBaseURL, "/"),
		APIKey:         strings.TrimSpace(req.APIKey),
		Models:         cleanModels,
		Enabled:        req.Enabled,
		IsDefault:      req.IsDefault,
		DefaultModelID: defaultModelID,
	}, nil
}

func validateImportBatch(
	req llmImportRequest,
	mode string,
	existingByID map[string]store.LLMProviderRecord,
) (normalized []store.LLMProviderRecord, warnings []string, valErrs []ImportValidationError) {
	warnings = []string{}
	if req.SchemaVersion != 0 && req.SchemaVersion != llmExportSchemaVersion {
		valErrs = append(valErrs, ImportValidationError{
			Index:   -1,
			Message: fmt.Sprintf("不支持的 schemaVersion=%d（当前仅支持 %d）", req.SchemaVersion, llmExportSchemaVersion),
		})
	}
	if len(req.Providers) == 0 {
		valErrs = append(valErrs, ImportValidationError{
			Index:   -1,
			Message: "providers 列表不能为空，至少需要包含 1 个提供商",
		})
	}

	normalized = make([]store.LLMProviderRecord, 0, len(req.Providers))
	seenIDs := make(map[string]int, len(req.Providers))
	defaultCount := 0

	for idx, item := range req.Providers {
		pid := strings.TrimSpace(item.ProviderID)
		rec, vErr := validateAndNormalizeProvider(pid, upsertProviderRequest{
			DisplayName:    item.DisplayName,
			Protocol:       item.Protocol,
			BaseURL:        item.BaseURL,
			APIKey:         item.APIKey,
			Models:         item.Models,
			Enabled:        item.Enabled,
			IsDefault:      item.IsDefault,
			DefaultModelID: item.DefaultModelID,
		})
		if vErr != nil {
			valErrs = append(valErrs, ImportValidationError{
				Index:      idx,
				ProviderID: pid,
				Message:    vErr.Error(),
			})
			continue
		}
		if prevIdx, dup := seenIDs[rec.ProviderID]; dup {
			valErrs = append(valErrs, ImportValidationError{
				Index:      idx,
				ProviderID: rec.ProviderID,
				Message:    fmt.Sprintf("providerId %q 与第 %d 项重复", rec.ProviderID, prevIdx+1),
			})
			continue
		}
		seenIDs[rec.ProviderID] = idx

		if rec.IsDefault {
			defaultCount++
		}

		if rec.APIKey == "" {
			if mode == "merge" {
				if prev, existed := existingByID[rec.ProviderID]; existed && prev.APIKey != "" {
					if !httputil.SameOriginURL(rec.BaseURL, prev.BaseURL) {
						valErrs = append(valErrs, ImportValidationError{
							Index:      idx,
							ProviderID: rec.ProviderID,
							Message:    "merge 模式下变更 baseUrl 域名时必须重新提供 apiKey",
						})
						continue
					}
					warnings = append(warnings, fmt.Sprintf("%s：apiKey 为空，合并时将保留当前已存密钥", rec.ProviderID))
				} else {
					warnings = append(warnings, fmt.Sprintf("%s：未填写 apiKey（仅适用于无需鉴权的本地/内网网关）", rec.ProviderID))
				}
			} else {
				warnings = append(warnings, fmt.Sprintf("%s：未填写 apiKey（全量替换模式不会继承旧密钥）", rec.ProviderID))
			}
		}

		normalized = append(normalized, rec)
	}

	if defaultCount > 1 {
		valErrs = append(valErrs, ImportValidationError{
			Index:   -1,
			Message: fmt.Sprintf("同一批导入最多只能指定 1 个全局默认提供商（当前有 %d 个 isDefault=true）", defaultCount),
		})
	}
	return normalized, warnings, valErrs
}

func buildDryRunSummary(
	normalized []store.LLMProviderRecord,
	existingByID map[string]store.LLMProviderRecord,
	existingOrder []string,
	mode string,
	warnings []string,
	runningCount int,
) LLMImportSummary {
	created := []string{}
	updated := []string{}
	deleted := []string{}
	if warnings == nil {
		warnings = []string{}
	}
	kept := make(map[string]struct{}, len(normalized))
	for _, rec := range normalized {
		kept[rec.ProviderID] = struct{}{}
		if _, existed := existingByID[rec.ProviderID]; existed {
			updated = append(updated, rec.ProviderID)
		} else {
			created = append(created, rec.ProviderID)
		}
	}
	if mode == "replace" {
		for _, id := range existingOrder {
			if _, ok := kept[id]; !ok {
				deleted = append(deleted, id)
			}
		}
	}
	return LLMImportSummary{
		Created:          created,
		Updated:          updated,
		Deleted:          deleted,
		Warnings:         warnings,
		RunningInstances: runningCount,
	}
}

func toExportProvider(rec store.LLMProviderRecord) LLMExportProvider {
	models := rec.Models
	if models == nil {
		models = []store.LLMModelSpec{}
	}
	return LLMExportProvider{
		ProviderID:     rec.ProviderID,
		DisplayName:    rec.DisplayName,
		Protocol:       rec.Protocol,
		BaseURL:        rec.BaseURL,
		APIKey:         rec.APIKey,
		Models:         models,
		Enabled:        rec.Enabled,
		IsDefault:      rec.IsDefault,
		DefaultModelID: rec.DefaultModelID,
	}
}

func (h *Handler) handleExportLLMProviders(w http.ResponseWriter, r *http.Request) {
	var req llmExportRequest
	if _, err := httputil.DecodeOptionalJSON(w, r, 16<<10, &req); err != nil {
		httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidJSON, "invalid json payload: "+err.Error())
		return
	}

	var records []store.LLMProviderRecord
	filenamePrefix := "dsh-cloud-llm-providers"
	if targetID := strings.TrimSpace(req.ProviderID); targetID != "" {
		if !providerIDPattern.MatchString(targetID) {
			httputil.WriteAPIError(w, http.StatusBadRequest, httputil.ErrCodeInvalidRequest, "invalid providerId")
			return
		}
		rec, err := h.store.GetLLMProvider(r.Context(), targetID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				httputil.WriteAPIError(w, http.StatusNotFound, httputil.ErrCodeNotFound, "provider not found")
				return
			}
			httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
			return
		}
		records = []store.LLMProviderRecord{rec}
		filenamePrefix = "dsh-cloud-llm-" + targetID
	} else {
		list, err := h.store.ListLLMProviders(r.Context())
		if err != nil {
			httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
			return
		}
		records = list
	}

	exported := make([]LLMExportProvider, 0, len(records))
	for _, rec := range records {
		exported = append(exported, toExportProvider(rec))
	}
	now := time.Now().UTC()
	doc := LLMExportDocument{
		SchemaVersion: llmExportSchemaVersion,
		ExportedAt:    now,
		Providers:     exported,
	}
	payload, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, "failed to encode export json: "+err.Error())
		return
	}
	payload = append(payload, '\n')

	filename := fmt.Sprintf("%s-%s.json", filenamePrefix, now.Format("20060102-150405"))
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", filename))
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(payload)
}

func (h *Handler) handleImportLLMProviders(w http.ResponseWriter, r *http.Request) {
	var req llmImportRequest
	if err := httputil.DecodeJSON(w, r, 2<<20, &req); err != nil {
		httputil.WriteJSON(w, http.StatusBadRequest, map[string]any{
			"code":  httputil.ErrCodeInvalidJSON,
			"error": "JSON 格式解析失败: " + err.Error(),
			"errors": []ImportValidationError{
				{Index: -1, Message: "JSON 格式解析失败: " + err.Error()},
			},
		})
		return
	}

	mode := strings.ToLower(strings.TrimSpace(req.Mode))
	if mode == "" {
		mode = "merge"
	}
	if mode != "merge" && mode != "replace" {
		httputil.WriteJSON(w, http.StatusBadRequest, map[string]any{
			"code":  httputil.ErrCodeInvalidRequest,
			"error": "不支持的导入模式，仅支持 merge 或 replace",
			"errors": []ImportValidationError{
				{Index: -1, Message: fmt.Sprintf("unsupported mode %q: must be merge or replace", req.Mode)},
			},
		})
		return
	}

	existingList, err := h.store.ListLLMProviders(r.Context())
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	existingByID := make(map[string]store.LLMProviderRecord, len(existingList))
	existingOrder := make([]string, 0, len(existingList))
	for _, rec := range existingList {
		existingByID[rec.ProviderID] = rec
		existingOrder = append(existingOrder, rec.ProviderID)
	}

	normalized, warnings, valErrs := validateImportBatch(req, mode, existingByID)
	if len(valErrs) > 0 {
		httputil.WriteJSON(w, http.StatusBadRequest, map[string]any{
			"code":   httputil.ErrCodeInvalidRequest,
			"error":  fmt.Sprintf("导入校验失败，共 %d 处错误", len(valErrs)),
			"errors": valErrs,
		})
		return
	}

	runningCount := 0
	if h.manager != nil {
		runningCount = h.manager.RunningCount()
	}

	if req.DryRun {
		httputil.WriteJSON(w, http.StatusOK, map[string]any{
			"mode":    mode,
			"dryRun":  true,
			"summary": buildDryRunSummary(normalized, existingByID, existingOrder, mode, warnings, runningCount),
		})
		return
	}

	importRes, err := h.store.ImportLLMProviders(r.Context(), normalized, mode == "replace")
	if err != nil {
		if errors.Is(err, store.ErrOriginChangeRequiresAPIKey) {
			httputil.WriteJSON(w, http.StatusBadRequest, map[string]any{
				"code":  httputil.ErrCodeInvalidRequest,
				"error": "导入校验失败：" + err.Error(),
				"errors": []ImportValidationError{
					{Index: -1, Message: err.Error()},
				},
			})
			return
		}
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	if h.llmProxy != nil {
		if err := h.llmProxy.ReloadProviders(r.Context()); err != nil {
			slog.Warn("admin failed to reload llmproxy providers after import", "error", err)
		}
	}

	refreshed, err := h.store.ListLLMProviders(r.Context())
	if err != nil {
		httputil.WriteAPIError(w, http.StatusInternalServerError, httputil.ErrCodeInternalError, err.Error())
		return
	}
	views := make([]ProviderView, 0, len(refreshed))
	for _, rec := range refreshed {
		views = append(views, toProviderView(rec))
	}

	httputil.WriteJSON(w, http.StatusOK, map[string]any{
		"mode":   mode,
		"dryRun": false,
		"summary": LLMImportSummary{
			Created:          importRes.Created,
			Updated:          importRes.Updated,
			Deleted:          importRes.Deleted,
			Warnings:         warnings,
			RunningInstances: runningCount,
		},
		"providers": views,
	})
}
