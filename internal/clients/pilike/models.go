package pilike

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/tailscale/aperture-cli/internal/config"
)

// nonChatModelPattern matches non-chat/non-coding model IDs (TTS, transcription,
// embeddings, image/video/music generation, realtime audio, moderation,
// robotics, and decision-only runners) so the default interactive model picker
// stays focused on coding models. Users can still reveal them with Tab.
var nonChatModelPattern = regexp.MustCompile(
	`(?i)(?:^|[-_./:])(?:` +
		`tts|transcribe|whisper|embedding|embed|moderation|realtime|audio|image|` +
		`sora|veo|imagen|lyria|aqa|computer-use|deep-research|live|search-api|` +
		`dall-e|babbage|davinci|omni-moderation|voxtral|nano-banana|genie|` +
		`robotics|decision|safeguard|codex-mini` +
		`)(?:$|[-_./:])`,
)

var (
	datedSnapshotPattern = regexp.MustCompile(`(?:^|[-_])(?:20\d{2}-?\d{2}-?\d{2}|\d{2}-20\d{2})(?:$|[-_])`)
	claudeVerPattern     = regexp.MustCompile(`(?i)claude-(?:opus|sonnet|haiku|fable)-(\d+)(?:-(\d{1,2}))?(?:$|[-_])`)
	tokenVerPattern      = regexp.MustCompile(`(?i)(?:^|[-_./:])(?:v|gpt-|gemini-|gemma-|qwen|grok-|glm-|m|k|o|nova-|llama-?)(\d{1,2})(?:\.(\d{1,2}))?(?:$|[-_./:])`)
)

// isNonChatModel reports whether a bare model ID is a specialized non-chat
// modality (audio, TTS, embeddings, image/video, etc.).
func isNonChatModel(id string) bool {
	if id == "chat-latest" {
		return true
	}
	return nonChatModelPattern.MatchString(id)
}

// orderedPickerModels returns bare model IDs ordered newest-first for the
// interactive model menu. Unless showAll is true, non-chat models are filtered
// out (falling back to all models if every model in the provider is non-chat).
// hiddenCount reports how many models were filtered out.
func orderedPickerModels(p config.ProviderInfo, showAll bool) (shown []string, hiddenCount int) {
	if len(p.Models) == 0 {
		return nil, 0
	}
	if showAll {
		return sortModelsForPicker(p.Models), 0
	}
	chat := make([]string, 0, len(p.Models))
	for _, id := range p.Models {
		if !isNonChatModel(id) {
			chat = append(chat, id)
		}
	}
	if len(chat) == 0 {
		return sortModelsForPicker(p.Models), 0
	}
	return sortModelsForPicker(chat), len(p.Models) - len(chat)
}

type modelSortKey struct {
	vendor    string
	family    string
	version   []int
	isDated   bool
	isPreview bool
	tierRank  int
	id        string
}

func sortModelsForPicker(ids []string) []string {
	type keyed struct {
		id  string
		key modelSortKey
	}
	items := make([]keyed, len(ids))
	for i, id := range ids {
		items[i] = keyed{id: id, key: parseModelSortKey(id)}
	}
	slices.SortFunc(items, func(a, b keyed) int {
		if c := cmp.Compare(a.key.vendor, b.key.vendor); c != 0 {
			return c
		}
		if c := cmp.Compare(a.key.family, b.key.family); c != 0 {
			return c
		}
		if c := compareVersionsDesc(a.key.version, b.key.version); c != 0 {
			return c
		}
		if a.key.isDated != b.key.isDated {
			if !a.key.isDated {
				return -1
			}
			return 1
		}
		if a.key.isPreview != b.key.isPreview {
			if !a.key.isPreview {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(a.key.tierRank, b.key.tierRank); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	out := make([]string, len(items))
	for i, it := range items {
		out[i] = it.id
	}
	return out
}

func compareVersionsDesc(a, b []int) int {
	if len(a) == 0 && len(b) == 0 {
		return 0
	}
	if len(a) == 0 {
		return 1
	}
	if len(b) == 0 {
		return -1
	}
	n := max(len(a), len(b))
	for i := range n {
		av, bv := 0, 0
		if i < len(a) {
			av = a[i]
		}
		if i < len(b) {
			bv = b[i]
		}
		if av != bv {
			return cmp.Compare(bv, av) // descending
		}
	}
	return 0
}

func parseModelSortKey(id string) modelSortKey {
	lower := strings.ToLower(id)
	vendor, slug := splitVendorAndSlug(lower)
	clean := datedSnapshotPattern.ReplaceAllString(slug, "-")
	return modelSortKey{
		vendor:    vendor,
		family:    extractFamily(slug),
		version:   extractVersion(clean),
		isDated:   datedSnapshotPattern.MatchString(slug),
		isPreview: strings.Contains(slug, "preview") || strings.Contains(slug, "-exp"),
		tierRank:  modelTierRank(slug),
		id:        lower,
	}
}

func splitVendorAndSlug(lower string) (vendor, slug string) {
	trimmed := strings.TrimPrefix(lower, "~")
	if v, rest, ok := strings.Cut(trimmed, "/"); ok {
		return v, rest
	}
	// Bedrock IDs use region.vendor.model or vendor.model (e.g.
	// us.anthropic.claude-opus-4-6-v1, openai.gpt-5.4, deepseek.v3.2).
	parts := strings.SplitN(trimmed, ".", 3)
	if len(parts) == 3 && len(parts[0]) == 2 {
		return parts[1], parts[2]
	}
	if len(parts) >= 2 && isAlphabetic(parts[0]) && !strings.HasPrefix(parts[0], "gpt") {
		return parts[0], strings.TrimPrefix(trimmed, parts[0]+".")
	}
	return "", trimmed
}

func isAlphabetic(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < 'a' || s[i] > 'z' {
			return false
		}
	}
	return true
}

func extractFamily(slug string) string {
	// Leading alphabetic prefix (e.g. "gemini", "gemma", "claude", "gpt", "o", "qwen").
	i := 0
	for i < len(slug) && slug[i] >= 'a' && slug[i] <= 'z' {
		i++
	}
	if i == 0 {
		return slug
	}
	return slug[:i]
}

func extractVersion(cleanSlug string) []int {
	if m := claudeVerPattern.FindStringSubmatch(cleanSlug); m != nil {
		return parseVerParts(m[1], m[2])
	}
	if m := tokenVerPattern.FindStringSubmatch(cleanSlug); m != nil {
		return parseVerParts(m[1], m[2])
	}
	return nil
}

func parseVerParts(majorStr, minorStr string) []int {
	major, err := strconv.Atoi(majorStr)
	if err != nil {
		return nil
	}
	if minorStr == "" {
		return []int{major}
	}
	minor, err := strconv.Atoi(minorStr)
	if err != nil {
		return []int{major}
	}
	return []int{major, minor}
}

func modelTierRank(slug string) int {
	switch {
	case strings.Contains(slug, "lite"), strings.Contains(slug, "nano"), strings.Contains(slug, "micro"):
		return 4
	case strings.Contains(slug, "opus"), strings.Contains(slug, "astra"), strings.Contains(slug, "neon"),
		strings.Contains(slug, "-pro"), strings.HasSuffix(slug, "pro"), strings.Contains(slug, "-max"):
		return 0
	case strings.Contains(slug, "sonnet"), strings.Contains(slug, "terra"), strings.Contains(slug, "hydrogen"),
		strings.Contains(slug, "-plus"):
		return 1
	case strings.Contains(slug, "fable"), strings.Contains(slug, "carbon"), strings.Contains(slug, "sol"),
		strings.Contains(slug, "coder"), strings.Contains(slug, "thinking"):
		return 2
	case strings.Contains(slug, "haiku"), strings.Contains(slug, "argon"), strings.Contains(slug, "flash"),
		strings.Contains(slug, "luna"), strings.Contains(slug, "mini"):
		return 3
	default:
		// Unqualified base models (e.g. gpt-5.4, gpt-4o, o3) rank above
		// smaller mini/flash/lite variants of the same version.
		return 2
	}
}

// formatModelDescription builds a compact dimmed summary for a picker row
// (e.g. "1M ctx · $3/$15") from any metadata Aperture returned in /v1/models.
func formatModelDescription(p config.ProviderInfo, id string) string {
	info, ok := p.ModelInfoFor(id)
	if !ok {
		return ""
	}
	var parts []string
	if info.ContextWindow > 0 {
		parts = append(parts, formatContextTokens(info.ContextWindow)+" ctx")
	}
	if info.Pricing != nil {
		in := roundPerMillion(info.Pricing.Input)
		out := roundPerMillion(info.Pricing.Output)
		parts = append(parts, fmt.Sprintf("$%s/$%s", formatPrice(in), formatPrice(out)))
	}
	return strings.Join(parts, " · ")
}

func formatContextTokens(n int) string {
	if n >= 1_000_000 {
		m := float64(n) / 1_000_000
		if math.Abs(m-math.Round(m)) < 0.08 {
			return fmt.Sprintf("%.0fM", math.Round(m))
		}
		return fmt.Sprintf("%.1fM", m)
	}
	if n >= 1000 {
		return fmt.Sprintf("%dK", n/1000)
	}
	return strconv.Itoa(n)
}

func formatPrice(perMillion float64) string {
	if perMillion == math.Trunc(perMillion) {
		return fmt.Sprintf("%.0f", perMillion)
	}
	if math.Round(perMillion*100) == perMillion*100 {
		return fmt.Sprintf("%.2f", perMillion)
	}
	return strconv.FormatFloat(perMillion, 'f', -1, 64)
}
