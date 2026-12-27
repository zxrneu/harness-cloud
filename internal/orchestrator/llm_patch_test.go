package orchestrator

import (
	"encoding/json"
	"testing"

	"github.com/deepseek-ai/dsh-cloud/internal/store"
)

func TestRenderPiModelsJSONAndDefaultModel(t *testing.T) {
	providers := []store.LLMProviderRecord{
		{
			ProviderID:     "disabled-prov",
			DisplayName:    "Disabled",
			Protocol:       "openai-completions",
			BaseURL:        "https://disabled.example.com/v1",
			Enabled:        false,
			IsDefault:      true,
			DefaultModelID: "bad-model",
			Models:         []store.LLMModelSpec{{ID: "bad-model"}},
		},
		{
			ProviderID:     "deepseek-corp",
			DisplayName:    "DeepSeek Corp",
			Protocol:       "anthropic-messages",
			BaseURL:        "https://api.deepseek.com/anthropic",
			Enabled:        true,
			IsDefault:      true,
			DefaultModelID: "deepseek-reasoner",
			Models: []store.LLMModelSpec{
				{
					ID:               "deepseek-reasoner",
					Name:             "DeepSeek Reasoner",
					ContextWindow:    131072,
					MaxTokens:        16384,
					Input:            []string{"text", "image"},
					ReasoningEfforts: map[string]string{"high": "high"},
				},
			},
		},
		{
			ProviderID: "openai-lab",
			Protocol:   "openai-responses",
			BaseURL:    "https://api.openai.com/v1",
			Enabled:    true,
			Models:     []store.LLMModelSpec{{ID: "gpt-5"}},
		},
	}

	raw, err := RenderPiModelsJSON(providers, "http://host.containers.internal:18091/internal/llm", true)
	if err != nil {
		t.Fatalf("RenderPiModelsJSON: %v", err)
	}
	var doc piModelsFile
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal rendered models.json: %v", err)
	}
	if _, exists := doc.Providers["disabled-prov"]; exists {
		t.Fatal("disabled provider must not be rendered into models.json")
	}
	ds, ok := doc.Providers["deepseek-corp"]
	if !ok {
		t.Fatal("expected deepseek-corp in rendered models.json")
	}
	if ds.BaseURL != "http://host.containers.internal:18091/internal/llm/p/deepseek-corp" {
		t.Fatalf("unexpected deepseek-corp baseUrl: %q", ds.BaseURL)
	}
	if ds.API != "anthropic-messages" || ds.APIKey != "$DEEPSEEK_API_KEY" {
		t.Fatalf("unexpected deepseek-corp api/key: api=%q key=%q", ds.API, ds.APIKey)
	}
	if len(ds.Models) != 1 || !ds.Models[0].Reasoning || ds.Models[0].ContextWindow != 131072 || len(ds.Models[0].Input) != 2 {
		t.Fatalf("unexpected deepseek-corp model spec: %+v", ds.Models)
	}
	if _, ok := doc.Providers["openai-lab"]; !ok {
		t.Fatal("expected openai-lab in rendered models.json")
	}

	defProv, defModel := RenderPiDefaultModel(providers, true)
	if defProv != "deepseek-corp" || defModel != "deepseek-reasoner" {
		t.Fatalf("RenderPiDefaultModel = (%q, %q), want (deepseek-corp, deepseek-reasoner)", defProv, defModel)
	}

	// Legacy fallback when no enabled managed providers exist.
	legacyRaw, err := RenderPiModelsJSON(nil, "http://host.containers.internal:18091/internal/llm", true)
	if err != nil {
		t.Fatalf("RenderPiModelsJSON legacy: %v", err)
	}
	var legacyDoc piModelsFile
	if err := json.Unmarshal(legacyRaw, &legacyDoc); err != nil {
		t.Fatalf("unmarshal legacy models.json: %v", err)
	}
	leg, ok := legacyDoc.Providers["deepseek"]
	if !ok || leg.BaseURL != "http://host.containers.internal:18091/internal/llm" || leg.APIKey != "$DEEPSEEK_API_KEY" || len(leg.Models) < 2 {
		t.Fatalf("unexpected legacy provider spec: %+v", leg)
	}
	legProv, legModel := RenderPiDefaultModel(nil, true)
	if legProv != "deepseek" || legModel != "deepseek-chat" {
		t.Fatalf("legacy default = (%q, %q), want (deepseek, deepseek-chat)", legProv, legModel)
	}

	// Empty when neither managed providers nor legacy master key exist.
	emptyRaw, err := RenderPiModelsJSON(nil, "http://host.containers.internal:18091/internal/llm", false)
	if err != nil || len(emptyRaw) != 0 {
		t.Fatalf("expected empty models.json when no providers and no legacy key, got %q err=%v", string(emptyRaw), err)
	}
	emptyProv, emptyModel := RenderPiDefaultModel(nil, false)
	if emptyProv != "" || emptyModel != "" {
		t.Fatalf("expected empty default model, got (%q, %q)", emptyProv, emptyModel)
	}
}
