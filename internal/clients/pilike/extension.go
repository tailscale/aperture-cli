package pilike

import (
	"encoding/json"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tailscale/aperture-cli/internal/config"
)

// provider is the provider-config form accepted by the harness's
// pi.registerProvider(id, config) extension API. Field names match pi's
// documented models.json / registerProvider schema.
type provider struct {
	Name    string  `json:"name"`
	BaseURL string  `json:"baseUrl"`
	APIKey  string  `json:"apiKey"`
	Auth    string  `json:"auth,omitempty"`
	API     string  `json:"api"`
	Models  []model `json:"models"`
}

// registeredProvider pairs a namespaced provider ID with its config for
// rendering into pi.registerProvider(id, config).
type registeredProvider struct {
	ID     string
	Config provider
}

// model is one entry in a provider's model list.
//
// Token limits and cost are always populated because an omitted maxTokens
// reaches upstream Pi as a literal null and providers reject it. For variants
// with InheritCatalogCapabilities unset (upstream Pi), reasoning and input are
// also populated so --list-models never dereferences nil. Variants with
// InheritCatalogCapabilities set (Oh My Pi) omit reasoning and input so the
// harness inherits thinking ladders and vision support from its built-in
// model catalog.
type model struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Reasoning     *bool    `json:"reasoning,omitempty"`
	Input         []string `json:"input,omitempty"`
	ContextWindow int      `json:"contextWindow"`
	MaxTokens     int      `json:"maxTokens"`
	Cost          cost     `json:"cost"`
}

// Fallback token limits used when GET /v1/models omits context_window_tokens
// or max_output_tokens for a model.
const (
	defaultContextWindow = 128000
	defaultMaxTokens     = 16384
)

// cost is the harness's per-million-token rate block (USD per 1M tokens).
type cost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
}

// roundPerMillion converts a USD-per-token rate from Aperture's /v1/models
// into a USD-per-million-tokens rate rounded to 6 decimal places to avoid
// IEEE-754 noise such as 0.10000000000000002.
func roundPerMillion(perToken float64) float64 {
	return math.Round(perToken*1e12) / 1e6
}

// namespacedProviderID namespaces the Aperture provider ID so registering it
// can never overwrite one of the harness's built-in providers (the harness
// merges a registration into a same-named built-in, which would silently
// retarget the user's own "anthropic" or "openai" models at Aperture).
func namespacedProviderID(providerID string) string {
	return "aperture-" + providerID
}

// modelRef is the "provider/model" reference the harness's --model flag
// expects, built from the namespaced provider ID and a bare model ID.
func modelRef(providerID, m string) string {
	return namespacedProviderID(providerID) + "/" + stripProviderPrefix(m)
}

// baseURL returns the endpoint the harness should call for this backend. The
// suffix differs per wire protocol: OpenAI-style APIs are rooted at /v1,
// Anthropic takes the bare host because the harness appends /v1/messages
// itself, direct Gemini takes /v1beta, Vertex needs the project-scoped
// publisher path that Aperture's router matches, and Bedrock takes /bedrock.
func (b backend) baseURL(apertureHost string) string {
	host := strings.TrimRight(apertureHost, "/")
	switch b.id {
	case "anthropic":
		return host
	case "gemini":
		return host + "/v1beta"
	case "vertex":
		// The magic _aperture_auto_*_ placeholders are rewritten upstream,
		// as in internal/clients/opencode/sdk.go.
		return host + "/v1/projects/_aperture_auto_vertex_project_id_/locations/_aperture_auto_vertex_region_/publishers/google"
	case "bedrock":
		return host + "/bedrock"
	default:
		return host + "/v1"
	}
}

// buildProvider assembles the harness's provider config for one Aperture
// provider routed over the given backend.
func buildProvider(v Variant, apertureHost string, p config.ProviderInfo, b backend) provider {
	models := make([]model, len(p.Models))
	for i, m := range p.Models {
		entry := model{
			ID:            m,
			Name:          m,
			ContextWindow: defaultContextWindow,
			MaxTokens:     defaultMaxTokens,
		}
		if info, ok := p.ModelInfoFor(m); ok {
			if info.DisplayName != "" {
				entry.Name = info.DisplayName
			}
			if info.ContextWindow > 0 {
				entry.ContextWindow = info.ContextWindow
			}
			if info.MaxTokens > 0 {
				entry.MaxTokens = info.MaxTokens
			}
			if info.Pricing != nil {
				entry.Cost = cost{
					Input:      roundPerMillion(info.Pricing.Input),
					Output:     roundPerMillion(info.Pricing.Output),
					CacheRead:  roundPerMillion(info.Pricing.CacheRead),
					CacheWrite: roundPerMillion(info.Pricing.CacheWrite),
				}
			}
		}
		if entry.MaxTokens > entry.ContextWindow {
			entry.MaxTokens = entry.ContextWindow
		}
		if !v.InheritCatalogCapabilities {
			reasoningFalse := false
			entry.Reasoning = &reasoningFalse
			entry.Input = []string{"text"}
		}
		models[i] = entry
	}
	prov := provider{
		Name:    "Aperture (" + p.ID + ")",
		BaseURL: b.baseURL(apertureHost),
		APIKey:  "not-needed",
		API:     b.api,
		Models:  models,
	}
	if v.AnthropicAPIKeyAuth && b.api == "anthropic-messages" {
		prov.Auth = "apiKey"
	}
	return prov
}

// buildProviders assembles provider registrations for every compatible
// provider on the endpoint so the user can switch providers mid-session via
// /model without relaunching. The selected provider uses selectedBackend; each
// sibling uses its highest-priority compatible backend.
func buildProviders(v Variant, apertureHost string, all []config.ProviderInfo, selected config.ProviderInfo, selectedBackend backend) []registeredProvider {
	regs := make([]registeredProvider, 0, len(all)+1)
	seenSelected := false
	for _, p := range all {
		if p.ID == selected.ID {
			regs = append(regs, registeredProvider{
				ID:     namespacedProviderID(selected.ID),
				Config: buildProvider(v, apertureHost, selected, selectedBackend),
			})
			seenSelected = true
			continue
		}
		if len(p.Models) == 0 {
			continue
		}
		bs := backendsFor(v, p)
		if len(bs) == 0 {
			continue
		}
		regs = append(regs, registeredProvider{
			ID:     namespacedProviderID(p.ID),
			Config: buildProvider(v, apertureHost, p, bs[0]),
		})
	}
	if !seenSelected {
		regs = append(regs, registeredProvider{
			ID:     namespacedProviderID(selected.ID),
			Config: buildProvider(v, apertureHost, selected, selectedBackend),
		})
	}
	return regs
}

// extensionSource renders the JavaScript extension the harness loads with -e.
// Each provider config is emitted as marshaled JSON so no value needs hand
// escaping.
func extensionSource(v Variant, regs []registeredProvider) (string, error) {
	var sb strings.Builder
	sb.WriteString(v.ExtensionHeader)
	sb.WriteString("export default function (pi) {\n")
	for _, r := range regs {
		id, err := json.Marshal(r.ID)
		if err != nil {
			return "", err
		}
		cfg, err := json.MarshalIndent(r.Config, "  ", "  ")
		if err != nil {
			return "", err
		}
		sb.WriteString("  pi.registerProvider(")
		sb.Write(id)
		sb.WriteString(", ")
		sb.Write(cfg)
		sb.WriteString(");\n")
	}
	sb.WriteString("}\n")
	return sb.String(), nil
}

// extensionGlob matches every extension this package has ever written into a
// client config directory. os.CreateTemp fills the * with a unique suffix.
const extensionGlob = "tmp_aperture_provider_*.js"

// sweepOrphanedExtensions removes extensions left behind by earlier launches.
// The cleanup function returned by writeProviderExtension only runs when the
// child exits normally, so a crash, a kill, or a panic strands the file, and
// each one embeds the tailnet hostname.
//
// Removing a file that a running launch is still using is safe: the harness
// reads the extension once at startup and never reopens it, so unlinking it
// afterwards does not affect that process. Removal errors are ignored for the
// same reason they are unlikely to matter — a file another process holds open
// is not a reason to fail this launch.
//
// Files younger than sweepGrace are left alone: a sibling launch may still be
// waiting for its child to read the extension, and the gap between the write
// and the read is exactly where a concurrent sweep would strike.
func sweepOrphanedExtensions(dir string) {
	matches, err := filepath.Glob(filepath.Join(dir, extensionGlob))
	if err != nil {
		return
	}
	for _, m := range matches {
		if info, err := os.Stat(m); err == nil && time.Since(info.ModTime()) < sweepGrace {
			continue
		}
		_ = os.Remove(m)
	}
}

// sweepGrace is the age a stranded extension must reach before a later
// launch sweeps it. It covers a sibling launch's startup window.
const sweepGrace = time.Minute

// writeProviderExtension writes the per-launch extension and returns its
// path plus a cleanup function that removes the file. Extensions stranded by
// an earlier launch are swept first; see sweepOrphanedExtensions.
//
// Routing the harness through an extension rather than its own models.json is
// deliberate. The harness reads models.json from the directory named by
// PI_CODING_AGENT_DIR, but that same directory also roots settings.json,
// auth.json, sessions, themes, and extensions. Redirecting it would hide the
// user's saved logins, settings, and session history — breaking --continue
// and --resume — so instead we inject the provider for one run and leave
// the harness's own config directory untouched.
func writeProviderExtension(v Variant, apertureHost string, all []config.ProviderInfo, p config.ProviderInfo, b backend) (string, func(), error) {
	regs := buildProviders(v, apertureHost, all, p, b)
	src, err := extensionSource(v, regs)
	if err != nil {
		return "", nil, err
	}
	dir, err := config.ClientConfigDir(v.ConfigDir)
	if err != nil {
		return "", nil, err
	}
	sweepOrphanedExtensions(dir)
	f, err := os.CreateTemp(dir, extensionGlob)
	if err != nil {
		return "", nil, err
	}
	path := f.Name()
	remove := func() { _ = os.Remove(path) }
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		remove()
		return "", nil, err
	}
	if _, err := f.WriteString(src); err != nil {
		_ = f.Close()
		remove()
		return "", nil, err
	}
	if err := f.Close(); err != nil {
		remove()
		return "", nil, err
	}
	return path, remove, nil
}
