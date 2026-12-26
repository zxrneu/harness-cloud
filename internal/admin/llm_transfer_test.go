package admin

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

func TestNormalizeLLMModel(t *testing.T) {
	t.Run("rejects blank model id", func(t *testing.T) {
		if _, err := normalizeLLMModel(store.LLMModelSpec{ID: "   "}); err == nil || err.Error() != "model id is required" {
			t.Fatalf("expected model id is required, got %v", err)
		}
	})

	t.Run("normalizes inputs, trims fields, keeps nil reasoning when empty", func(t *testing.T) {
		got, err := normalizeLLMModel(store.LLMModelSpec{
			ID:            "  deepseek-chat  ",
			Name:          "  DeepSeek Chat  ",
			ContextWindow: 65536,
			MaxTokens:     8192,
			Input:         []string{" Text ", "IMAGE", "text", "audio"},
		})
		if err != nil {
			t.Fatalf("normalizeLLMModel: %v", err)
		}
		if got.ID != "deepseek-chat" || got.Name != "DeepSeek Chat" {
			t.Fatalf("unexpected trimmed ID/Name: %+v", got)
		}
		if !reflect.DeepEqual(got.Input, []string{"text", "image"}) {
			t.Fatalf("unexpected inputs: %#v", got.Input)
		}
		if got.ReasoningEfforts != nil {
			t.Fatalf("expected nil ReasoningEfforts when empty, got %#v", got.ReasoningEfforts)
		}

		// Unknown-only inputs default to ["text"].
		gotDefault, err := normalizeLLMModel(store.LLMModelSpec{ID: "m2", Input: []string{"audio", "video"}})
		if err != nil {
			t.Fatalf("normalizeLLMModel default input: %v", err)
		}
		if !reflect.DeepEqual(gotDefault.Input, []string{"text"}) {
			t.Fatalf("expected default [text], got %#v", gotDefault.Input)
		}
	})

	t.Run("normalizes valid reasoningEfforts and preserves off value", func(t *testing.T) {
		got, err := normalizeLLMModel(store.LLMModelSpec{
			ID: "m1",
			ReasoningEfforts: map[string]string{
				"LOW":    "",
				" High ": " custom ",
				" OFF ":  "",
			},
		})
		if err != nil {
			t.Fatalf("normalizeLLMModel: %v", err)
		}
		want := map[string]string{
			"low":  "low",
			"high": "custom",
			"off":  "",
		}
		if !reflect.DeepEqual(got.ReasoningEfforts, want) {
			t.Fatalf("got %#v, want %#v", got.ReasoningEfforts, want)
		}

		gotOffNonEmpty, err := normalizeLLMModel(store.LLMModelSpec{
			ID:               "m1",
			ReasoningEfforts: map[string]string{"off": " none ", "medium": ""},
		})
		if err != nil {
			t.Fatalf("normalizeLLMModel off=none: %v", err)
		}
		if gotOffNonEmpty.ReasoningEfforts["off"] != "none" || gotOffNonEmpty.ReasoningEfforts["medium"] != "medium" {
			t.Fatalf("unexpected reasoning map: %#v", gotOffNonEmpty.ReasoningEfforts)
		}
	})

	t.Run("rejects unsupported reasoning level quoting raw level", func(t *testing.T) {
		_, err := normalizeLLMModel(store.LLMModelSpec{
			ID:               "m1",
			ReasoningEfforts: map[string]string{" Turbo ": "x"},
		})
		want := `unsupported reasoning level " Turbo " on model "m1"`
		if err == nil || err.Error() != want {
			t.Fatalf("got err=%v, want %q", err, want)
		}
	})

	t.Run("rejects reasoningEfforts containing only off", func(t *testing.T) {
		for _, efforts := range []map[string]string{{"off": ""}, {" OFF ": "none"}} {
			_, err := normalizeLLMModel(store.LLMModelSpec{ID: "m1", ReasoningEfforts: efforts})
			want := `model "m1" reasoningEfforts must include at least one level besides off`
			if err == nil || err.Error() != want {
				t.Fatalf("for %#v: got err=%v, want %q", efforts, err, want)
			}
		}
	})

	t.Run("validates token limits after reasoningEfforts", func(t *testing.T) {
		// Precedence: ReasoningEfforts error beats negative ContextWindow & MaxTokens.
		_, err := normalizeLLMModel(store.LLMModelSpec{
			ID:               "m1",
			ReasoningEfforts: map[string]string{"off": ""},
			ContextWindow:    -1,
			MaxTokens:        -2,
		})
		if err == nil || !strings.Contains(err.Error(), "reasoningEfforts") {
			t.Fatalf("expected reasoningEfforts error first, got %v", err)
		}

		// Precedence: negative ContextWindow beats negative MaxTokens.
		_, err = normalizeLLMModel(store.LLMModelSpec{
			ID:            "m1",
			ContextWindow: -1,
			MaxTokens:     -2,
		})
		if err == nil || err.Error() != `model "m1" contextWindow cannot be negative` {
			t.Fatalf("expected contextWindow error, got %v", err)
		}

		_, err = normalizeLLMModel(store.LLMModelSpec{
			ID:        "m1",
			MaxTokens: -5,
		})
		if err == nil || err.Error() != `model "m1" maxTokens cannot be negative` {
			t.Fatalf("expected maxTokens error, got %v", err)
		}
	})
}

func TestValidateAndNormalizeProviderEdgeCases(t *testing.T) {
	validReq := func() upsertProviderRequest {
		return upsertProviderRequest{
			DisplayName: "My Provider",
			Protocol:    "openai-completions",
			BaseURL:     " https://api.example.com/v1/ ",
			APIKey:      "  sk-123  ",
			Models:      []store.LLMModelSpec{{ID: "m1"}},
			Enabled:     true,
		}
	}

	t.Run("invalid providerId quotes raw input", func(t *testing.T) {
		for _, badID := range []string{"BadUpper", "has space", "-leading", strings.Repeat("a", 64)} {
			_, err := validateAndNormalizeProvider(badID, validReq())
			if err == nil || !strings.Contains(err.Error(), `invalid providerId "`) {
				t.Fatalf("id=%q: expected invalid providerId error, got %v", badID, err)
			}
		}
	})

	t.Run("protocol must match exact allowlist without trimming", func(t *testing.T) {
		req := validReq()
		req.Protocol = " openai-completions "
		_, err := validateAndNormalizeProvider("p1", req)
		if err == nil || !strings.Contains(err.Error(), "unsupported protocol") {
			t.Fatalf("expected unsupported protocol error, got %v", err)
		}
	})

	t.Run("baseUrl validation and trailing slash trimming", func(t *testing.T) {
		for _, badURL := range []string{"", "ftp://example.com", "https://"} {
			req := validReq()
			req.BaseURL = badURL
			if _, err := validateAndNormalizeProvider("p1", req); err == nil {
				t.Fatalf("expected error for baseUrl %q", badURL)
			}
		}
		rec, err := validateAndNormalizeProvider("p1", validReq())
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if rec.BaseURL != "https://api.example.com/v1" || rec.APIKey != "sk-123" {
			t.Fatalf("unexpected normalized baseUrl/apiKey: %+v", rec)
		}
	})

	t.Run("blank models skipped, duplicates rejected, empty models rejected", func(t *testing.T) {
		req := validReq()
		req.Models = []store.LLMModelSpec{{ID: "  "}, {ID: ""}}
		if _, err := validateAndNormalizeProvider("p1", req); err == nil || err.Error() != "at least one model id is required" {
			t.Fatalf("expected at least one model id error, got %v", err)
		}

		req.Models = []store.LLMModelSpec{{ID: "m1"}, {ID: " m1 "}}
		if _, err := validateAndNormalizeProvider("p1", req); err == nil || err.Error() != `duplicate model id "m1"` {
			t.Fatalf("expected duplicate model id error, got %v", err)
		}
	})

	t.Run("displayName fallback and defaultModelId check", func(t *testing.T) {
		req := validReq()
		req.DisplayName = "   "
		req.DefaultModelID = " missing "
		if _, err := validateAndNormalizeProvider("p1", req); err == nil || err.Error() != `defaultModelId "missing" is not in models list` {
			t.Fatalf("expected defaultModelId error, got %v", err)
		}

		req.DefaultModelID = " m1 "
		rec, err := validateAndNormalizeProvider(" p1 ", req)
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if rec.ProviderID != "p1" || rec.DisplayName != "p1" || rec.DefaultModelID != "m1" {
			t.Fatalf("unexpected normalized record: %+v", rec)
		}
	})
}

func TestValidateImportBatchEdgeCases(t *testing.T) {
	makeItem := func(id, baseURL, apiKey string, isDefault bool) LLMExportProvider {
		return LLMExportProvider{
			ProviderID: id,
			Protocol:   "openai-completions",
			BaseURL:    baseURL,
			APIKey:     apiKey,
			Models:     []store.LLMModelSpec{{ID: "m1"}},
			Enabled:    true,
			IsDefault:  isDefault,
		}
	}

	t.Run("schemaVersion and empty providers validation", func(t *testing.T) {
		_, warnings, valErrs := validateImportBatch(llmImportRequest{SchemaVersion: 2}, "merge", nil)
		if warnings == nil || len(warnings) != 0 {
			t.Fatalf("expected non-nil empty warnings, got %#v", warnings)
		}
		if len(valErrs) != 2 {
			t.Fatalf("expected 2 global errors, got %+v", valErrs)
		}
		if valErrs[0].Index != -1 || valErrs[0].Message != "不支持的 schemaVersion=2（当前仅支持 1）" {
			t.Fatalf("unexpected schemaVersion error: %+v", valErrs[0])
		}
		if valErrs[1].Index != -1 || valErrs[1].Message != "providers 列表不能为空，至少需要包含 1 个提供商" {
			t.Fatalf("unexpected empty providers error: %+v", valErrs[1])
		}

		// schemaVersion 0 and 1 are both accepted.
		for _, sv := range []int{0, 1} {
			_, _, errs := validateImportBatch(llmImportRequest{
				SchemaVersion: sv,
				Providers:     []LLMExportProvider{makeItem("p1", "https://api.example.com/v1", "sk-1", false)},
			}, "merge", nil)
			if len(errs) != 0 {
				t.Fatalf("schemaVersion=%d: unexpected errors %+v", sv, errs)
			}
		}
	})

	t.Run("duplicate providerId reports 1-based index of first occurrence", func(t *testing.T) {
		req := llmImportRequest{
			SchemaVersion: 1,
			Providers: []LLMExportProvider{
				makeItem("p0", "https://api.example.com/v1", "sk-0", false),
				makeItem("p1", "https://api.example.com/v1", "sk-1", false),
				makeItem(" p0 ", "https://api.example.com/v1", "sk-2", false),
				makeItem("p1", "https://api.example.com/v1", "sk-3", false),
			},
		}
		_, _, valErrs := validateImportBatch(req, "merge", nil)
		if len(valErrs) != 2 {
			t.Fatalf("expected 2 duplicate errors, got %+v", valErrs)
		}
		if valErrs[0].Index != 2 || valErrs[0].ProviderID != "p0" || valErrs[0].Message != `providerId "p0" 与第 1 项重复` {
			t.Fatalf("unexpected dup[0]: %+v", valErrs[0])
		}
		if valErrs[1].Index != 3 || valErrs[1].ProviderID != "p1" || valErrs[1].Message != `providerId "p1" 与第 2 项重复` {
			t.Fatalf("unexpected dup[1]: %+v", valErrs[1])
		}
	})

	t.Run("multiple isDefault and per-item model errors aggregated", func(t *testing.T) {
		badModelItem := makeItem("bad-model", "https://api.example.com/v1", "sk-1", false)
		badModelItem.Models = []store.LLMModelSpec{{ID: "m1", ReasoningEfforts: map[string]string{"off": ""}}}
		badDefaultModel := makeItem("bad-default", "https://api.example.com/v1", "sk-1", false)
		badDefaultModel.DefaultModelID = "missing"

		req := llmImportRequest{
			SchemaVersion: 1,
			Providers: []LLMExportProvider{
				makeItem("d1", "https://api.example.com/v1", "sk-1", true),
				badModelItem,
				makeItem("d2", "https://api.example.com/v1", "sk-2", true),
				badDefaultModel,
			},
		}
		_, _, valErrs := validateImportBatch(req, "merge", nil)
		if len(valErrs) != 3 {
			t.Fatalf("expected 3 errors, got %+v", valErrs)
		}
		if valErrs[0].Index != 1 || valErrs[0].ProviderID != "bad-model" || !strings.Contains(valErrs[0].Message, "reasoningEfforts") {
			t.Fatalf("unexpected err[0]: %+v", valErrs[0])
		}
		if valErrs[1].Index != 3 || valErrs[1].ProviderID != "bad-default" || !strings.Contains(valErrs[1].Message, "defaultModelId") {
			t.Fatalf("unexpected err[1]: %+v", valErrs[1])
		}
		if valErrs[2].Index != -1 || valErrs[2].Message != "同一批导入最多只能指定 1 个全局默认提供商（当前有 2 个 isDefault=true）" {
			t.Fatalf("unexpected err[2]: %+v", valErrs[2])
		}
	})

	t.Run("empty apiKey matrix in merge and replace modes", func(t *testing.T) {
		existing := map[string]store.LLMProviderRecord{
			"kept-origin": {ProviderID: "kept-origin", BaseURL: "https://api.example.com/v1", APIKey: "sk-stored"},
			"diff-origin": {ProviderID: "diff-origin", BaseURL: "https://api.example.com/v1", APIKey: "sk-stored"},
			"no-key-prev": {ProviderID: "no-key-prev", BaseURL: "https://local.internal/v1", APIKey: ""},
		}

		// Merge mode: same-origin preserves key with warning, diff-origin errors, brand-new/empty-prev warns.
		normalized, warnings, valErrs := validateImportBatch(llmImportRequest{
			SchemaVersion: 1,
			Providers: []LLMExportProvider{
				makeItem("kept-origin", "https://api.example.com/v2", "", false),
				makeItem("diff-origin", "https://evil.example.net/v1", "", false),
				makeItem("no-key-prev", "https://local.internal/v2", "", false),
				makeItem("brand-new", "http://127.0.0.1:8000/v1", "", false),
			},
		}, "merge", existing)

		if len(valErrs) != 1 || valErrs[0].Index != 1 || valErrs[0].ProviderID != "diff-origin" || valErrs[0].Message != "merge 模式下变更 baseUrl 域名时必须重新提供 apiKey" {
			t.Fatalf("unexpected merge valErrs: %+v", valErrs)
		}
		if len(normalized) != 3 {
			t.Fatalf("expected cross-origin provider excluded from normalized, got len=%d", len(normalized))
		}
		wantWarnings := []string{
			"kept-origin：apiKey 为空，合并时将保留当前已存密钥",
			"no-key-prev：未填写 apiKey（仅适用于无需鉴权的本地/内网网关）",
			"brand-new：未填写 apiKey（仅适用于无需鉴权的本地/内网网关）",
		}
		if !reflect.DeepEqual(warnings, wantWarnings) {
			t.Fatalf("merge warnings:\ngot:  %#v\nwant: %#v", warnings, wantWarnings)
		}

		// Replace mode: cross-origin empty apiKey is allowed with replace warning.
		repNorm, repWarnings, repErrs := validateImportBatch(llmImportRequest{
			SchemaVersion: 1,
			Providers: []LLMExportProvider{
				makeItem("diff-origin", "https://other.example.net/v1", "", false),
			},
		}, "replace", existing)
		if len(repErrs) != 0 || len(repNorm) != 1 {
			t.Fatalf("expected replace mode to succeed, norm=%d errs=%+v", len(repNorm), repErrs)
		}
		if !reflect.DeepEqual(repWarnings, []string{"diff-origin：未填写 apiKey（全量替换模式不会继承旧密钥）"}) {
			t.Fatalf("unexpected replace warnings: %#v", repWarnings)
		}
	})
}

func TestBuildDryRunSummary(t *testing.T) {
	existingByID := map[string]store.LLMProviderRecord{
		"z-default": {ProviderID: "z-default"},
		"a-old":     {ProviderID: "a-old"},
		"b-kept":    {ProviderID: "b-kept"},
		"c-old":     {ProviderID: "c-old"},
	}
	existingOrder := []string{"z-default", "a-old", "b-kept", "c-old"}
	normalized := []store.LLMProviderRecord{
		{ProviderID: "n-new"},
		{ProviderID: "b-kept"},
	}

	mergeSummary := buildDryRunSummary(normalized, existingByID, existingOrder, "merge", nil, 3)
	if !reflect.DeepEqual(mergeSummary.Created, []string{"n-new"}) ||
		!reflect.DeepEqual(mergeSummary.Updated, []string{"b-kept"}) ||
		len(mergeSummary.Deleted) != 0 || mergeSummary.Deleted == nil ||
		len(mergeSummary.Warnings) != 0 || mergeSummary.Warnings == nil ||
		mergeSummary.RunningInstances != 3 {
		t.Fatalf("unexpected merge summary: %#v", mergeSummary)
	}

	// Ensure empty slices marshal as JSON [] (never null).
	raw, err := json.Marshal(mergeSummary)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	if strings.Contains(string(raw), "null") {
		t.Fatalf("expected non-null empty JSON arrays, got %s", string(raw))
	}

	// Replace mode preserves exact existingOrder for deleted IDs.
	replaceSummary := buildDryRunSummary(normalized, existingByID, existingOrder, "replace", []string{"w1"}, 1)
	wantDeleted := []string{"z-default", "a-old", "c-old"}
	if !reflect.DeepEqual(replaceSummary.Deleted, wantDeleted) {
		t.Fatalf("replace deleted: got %#v, want %#v", replaceSummary.Deleted, wantDeleted)
	}
	if !reflect.DeepEqual(replaceSummary.Warnings, []string{"w1"}) || replaceSummary.RunningInstances != 1 {
		t.Fatalf("unexpected replace summary metadata: %#v", replaceSummary)
	}
}
