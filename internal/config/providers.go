package config

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// Canonical API paths advertised by Aperture's GET /v1/models endpoint.
const (
	EndpointAnthropicMessages = "/v1/messages"
	EndpointOpenAIResponses   = "/v1/responses"
	EndpointOpenAIChat        = "/v1/chat/completions"
	EndpointGemini            = "/v1beta/models/{model}:generateContent"
	EndpointVertexGemini      = "/v1/projects/{project}/locations/{region}/publishers/google/models/{model}:generateContent"
	EndpointVertexClaude      = "/v1/projects/{project}/locations/{region}/publishers/anthropic/models/{model}:rawPredict"
	EndpointBedrockInvoke     = "/bedrock/model/{model}/invoke"
	EndpointBedrockConverse   = "/bedrock/model/{model}/converse"
)

// ModelInfo holds optional per-model metadata parsed from GET /v1/models.
type ModelInfo struct {
	DisplayName   string
	ContextWindow int
	MaxTokens     int
	Pricing       *ModelPricing
}

// ModelPricing holds per-token rates parsed from GET /v1/models (USD per token).
type ModelPricing struct {
	Input      float64
	Output     float64
	CacheRead  float64
	CacheWrite float64
}

// ProviderInfo is the provider-level view aggregated from GET /v1/models.
type ProviderInfo struct {
	ID                 string
	Name               string
	Description        string
	Models             []string
	ModelDetails       map[string]ModelInfo
	SupportedEndpoints map[string]bool
	Upstream           string
	RequiresClientAuth bool
}

// SupportsEndpoint reports whether Aperture advertises endpoint for this
// provider's models.
func (p ProviderInfo) SupportsEndpoint(endpoint string) bool {
	return p.SupportedEndpoints[endpoint]
}

// DisplayName returns the provider's Name, falling back to ID if Name is empty.
func (p ProviderInfo) DisplayName() string {
	if p.Name != "" {
		return p.Name
	}
	return p.ID
}

// ModelInfoFor returns any optional metadata recorded for model id.
func (p ProviderInfo) ModelInfoFor(id string) (ModelInfo, bool) {
	if p.ModelDetails == nil {
		return ModelInfo{}, false
	}
	info, ok := p.ModelDetails[id]
	return info, ok
}

type modelsResponse struct {
	Object string          `json:"object"`
	Data   json.RawMessage `json:"data"`
}

type modelEntry struct {
	ID                  string             `json:"id"`
	DisplayName         string             `json:"display_name"`
	ContextWindowTokens int                `json:"context_window_tokens"`
	MaxOutputTokens     int                `json:"max_output_tokens"`
	Pricing             *modelPricingEntry `json:"pricing"`
	SupportedEndpoints  []string           `json:"supported_endpoints"`
	Metadata            struct {
		Provider modelProvider `json:"provider"`
	} `json:"metadata"`
}

type modelPricingEntry struct {
	Input           json.RawMessage `json:"input"`
	Output          json.RawMessage `json:"output"`
	InputCacheRead  json.RawMessage `json:"input_cache_read"`
	InputCacheWrite json.RawMessage `json:"input_cache_write"`
}

func parseOptionalRate(raw json.RawMessage) (float64, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return 0, false
	}
	var s string
	var v float64
	if trimmed[0] == '"' {
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return 0, false
		}
		parsed, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return 0, false
		}
		v = parsed
	} else {
		if err := json.Unmarshal(trimmed, &v); err != nil {
			return 0, false
		}
	}
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
		return 0, false
	}
	return v, true
}

func parseModelPricing(raw *modelPricingEntry) *ModelPricing {
	if raw == nil {
		return nil
	}
	in, okIn := parseOptionalRate(raw.Input)
	out, okOut := parseOptionalRate(raw.Output)
	if !okIn || !okOut {
		return nil
	}
	p := &ModelPricing{Input: in, Output: out}
	if cr, ok := parseOptionalRate(raw.InputCacheRead); ok {
		p.CacheRead = cr
	}
	if cw, ok := parseOptionalRate(raw.InputCacheWrite); ok {
		p.CacheWrite = cw
	}
	return p
}

func extractModelInfo(m modelEntry) (ModelInfo, bool) {
	info := ModelInfo{
		DisplayName: m.DisplayName,
		Pricing:     parseModelPricing(m.Pricing),
	}
	if m.ContextWindowTokens > 0 {
		info.ContextWindow = m.ContextWindowTokens
	}
	if m.MaxOutputTokens > 0 {
		info.MaxTokens = m.MaxOutputTokens
	}
	hasMeta := info.DisplayName != "" || info.ContextWindow > 0 || info.MaxTokens > 0 || info.Pricing != nil
	return info, hasMeta
}

type modelProvider struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Description        string `json:"description"`
	RequiresClientAuth bool   `json:"requires_client_auth"`
	Upstream           string `json:"upstream"`
}

// ParseProviders parses GET /v1/models and aggregates its model rows by
// provider. Provider and model order follow their first appearance.
func ParseProviders(data []byte) ([]ProviderInfo, error) {
	var response modelsResponse
	if err := json.Unmarshal(data, &response); err != nil {
		return nil, fmt.Errorf("decode models response: %w", err)
	}
	if response.Object != "list" {
		return nil, fmt.Errorf("models response object is %q, want %q", response.Object, "list")
	}
	if response.Data == nil {
		return nil, fmt.Errorf("models response is missing data")
	}
	if bytes.Equal(bytes.TrimSpace(response.Data), []byte("null")) {
		return nil, fmt.Errorf("models response data must be an array")
	}

	var models []modelEntry
	if err := json.Unmarshal(response.Data, &models); err != nil {
		return nil, fmt.Errorf("decode models response data: %w", err)
	}

	var providers []ProviderInfo
	providerIndexes := make(map[string]int)
	seenModels := make(map[string]map[string]bool)
	for i, model := range models {
		if model.ID == "" {
			return nil, fmt.Errorf("model at data[%d] is missing id", i)
		}
		provider := model.Metadata.Provider
		if provider.ID == "" {
			return nil, fmt.Errorf("model %q is missing metadata.provider.id", model.ID)
		}
		if provider.Upstream == "" {
			return nil, fmt.Errorf("model %q provider %q is missing upstream", model.ID, provider.ID)
		}

		providerIndex, ok := providerIndexes[provider.ID]
		if !ok {
			providerIndex = len(providers)
			providerIndexes[provider.ID] = providerIndex
			seenModels[provider.ID] = make(map[string]bool)
			providers = append(providers, ProviderInfo{
				ID:                 provider.ID,
				Name:               provider.Name,
				Description:        provider.Description,
				SupportedEndpoints: make(map[string]bool),
				Upstream:           provider.Upstream,
				RequiresClientAuth: provider.RequiresClientAuth,
			})
		} else {
			existing := providers[providerIndex]
			if existing.Name != provider.Name ||
				existing.Description != provider.Description ||
				existing.Upstream != provider.Upstream ||
				existing.RequiresClientAuth != provider.RequiresClientAuth {
				return nil, fmt.Errorf("model %q has conflicting metadata for provider %q", model.ID, provider.ID)
			}
		}

		aggregated := &providers[providerIndex]
		if !seenModels[provider.ID][model.ID] {
			aggregated.Models = append(aggregated.Models, model.ID)
			seenModels[provider.ID][model.ID] = true
			if info, ok := extractModelInfo(model); ok {
				if aggregated.ModelDetails == nil {
					aggregated.ModelDetails = make(map[string]ModelInfo)
				}
				aggregated.ModelDetails[model.ID] = info
			}
		}
		for _, endpoint := range model.SupportedEndpoints {
			if endpoint != "" {
				aggregated.SupportedEndpoints[endpoint] = true
			}
		}
	}
	return providers, nil
}
