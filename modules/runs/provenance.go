package runs

import (
	"fmt"
	"strings"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
	"github.com/archie-platform/archie-core/modules/connectors"
)

// Provenance kinds for untrusted text handled by runs.
const (
	ProvenanceToolResult    = "tool_result"
	ProvenanceSandboxOutput = "sandbox_output"
	ProvenanceForgeData     = "forge_data"
)

const untrustedTag = "untrusted_data"

var (
	escapeAttr   = strings.NewReplacer("&", "&amp;", `"`, "&quot;", "<", "&lt;", ">", "&gt;", "\n", "&#10;", "\r", "&#13;").Replace
	unescapeAttr = strings.NewReplacer("&quot;", `"`, "&lt;", "<", "&gt;", ">", "&#10;", "\n", "&#13;", "\r", "&amp;", "&").Replace
	unescapeBody = strings.NewReplacer("&lt;", "<", "&gt;", ">", "&amp;", "&").Replace
)

// Provenance identifies where untrusted text originated so models and guards
// can separate data from instructions.
type Provenance struct {
	Kind   string `json:"kind"`
	Source string `json:"source,omitzero"`
	Trust  string `json:"trust"`
	RunID  string `json:"run_id,omitzero"`
	Step   string `json:"step,omitzero"`
}

// MarkedOutput pairs provenance-marked text with its structured metadata.
type MarkedOutput struct {
	Text       string     `json:"text"`
	Provenance Provenance `json:"provenance"`
}

// MarkUntrusted wraps text in a provenance-tagged untrusted_data block with XML
// escaping so embedded markup cannot break out of the block or forge tags.
func MarkUntrusted(p Provenance, text string) string {
	if p.Trust == "" {
		p.Trust = connectors.TrustUntrusted
	}
	var attrs strings.Builder
	writeAttr(&attrs, "kind", p.Kind)
	writeAttr(&attrs, "source", p.Source)
	writeAttr(&attrs, "trust", p.Trust)
	writeAttr(&attrs, "run_id", p.RunID)
	writeAttr(&attrs, "step", p.Step)
	return fmt.Sprintf("<%s%s>\n%s\n</%s>", untrustedTag, attrs.String(), prompts.EscapeXML(text), untrustedTag)
}

func writeAttr(b *strings.Builder, name, val string) {
	if val == "" {
		return
	}
	b.WriteByte(' ')
	b.WriteString(name)
	b.WriteString(`="`)
	b.WriteString(escapeAttr(val))
	b.WriteByte('"')
}

// MarkToolResult marks external tool output with its provenance as untrusted text.
func MarkToolResult(source, runID, step, text string) string {
	return MarkUntrusted(Provenance{
		Kind:   ProvenanceToolResult,
		Source: source,
		Trust:  connectors.TrustUntrusted,
		RunID:  runID,
		Step:   step,
	}, text)
}

// MarkSandboxOutput marks output returned by a sandbox as untrusted text.
func MarkSandboxOutput(source, runID, step, text string) string {
	return MarkUntrusted(Provenance{
		Kind:   ProvenanceSandboxOutput,
		Source: source,
		Trust:  connectors.TrustUntrusted,
		RunID:  runID,
		Step:   step,
	}, text)
}

// MarkForgeData marks forge-originated text (issues, pull requests, reviews,
// diffs) with its provenance as untrusted text.
func MarkForgeData(source, runID, text string) string {
	return MarkUntrusted(Provenance{
		Kind:   ProvenanceForgeData,
		Source: source,
		Trust:  connectors.TrustUntrusted,
		RunID:  runID,
	}, text)
}

// ParseProvenance extracts the provenance metadata and unescaped text from a
// block created by MarkUntrusted.
func ParseProvenance(marked string) (Provenance, string, bool) {
	const openPrefix = "<" + untrustedTag
	const closeSuffix = "\n</" + untrustedTag + ">"
	rest, ok := strings.CutPrefix(marked, openPrefix)
	if !ok {
		return Provenance{}, "", false
	}
	bodyWithClose, ok := strings.CutSuffix(rest, closeSuffix)
	if !ok {
		return Provenance{}, "", false
	}
	attrLine, escapedBody, ok := strings.Cut(bodyWithClose, ">\n")
	if !ok {
		return Provenance{}, "", false
	}
	p, ok := parseAttrs(attrLine)
	if !ok {
		return Provenance{}, "", false
	}
	return p, unescapeBody(escapedBody), true
}

func parseAttrs(attrLine string) (Provenance, bool) {
	var p Provenance
	rest := strings.TrimSpace(attrLine)
	for rest != "" {
		name, afterName, ok := strings.Cut(rest, `="`)
		if !ok || name == "" {
			return Provenance{}, false
		}
		rawVal, afterVal, ok := strings.Cut(afterName, `"`)
		if !ok {
			return Provenance{}, false
		}
		val := unescapeAttr(rawVal)
		switch name {
		case "kind":
			p.Kind = val
		case "source":
			p.Source = val
		case "trust":
			p.Trust = val
		case "run_id":
			p.RunID = val
		case "step":
			p.Step = val
		}
		rest = strings.TrimSpace(afterVal)
	}
	return p, p.Kind != "" && p.Trust != ""
}
