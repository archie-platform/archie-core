package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"

	"github.com/archie-platform/archie-core/internal/platform/sandboxagent/fsutil"
)

// EditParams are the parameters for the edit tool.
type EditParams struct {
	Path  string       `json:"path"`
	Edits []EditAction `json:"edits"`
}

// EditAction is a single search-and-replace operation.
type EditAction struct {
	OldText    string `json:"old_text"`
	NewText    string `json:"new_text"`
	ReplaceAll bool   `json:"replace_all,omitempty"`
}

var editSchema = Schema{
	Name:        "edit",
	Description: "Edit an existing file using exact text replacement. Each edit specifies old_text (must match exactly including whitespace) and new_text. Every old_text is matched against the original file and must be unique in it; set replace_all to true to replace every occurrence instead. Edits must not overlap - merge nearby changes into one edit. All edits are validated first and applied atomically: on any failure the file is left unchanged.",
	Parameters: json.RawMessage(`{
		"type": "object",
		"properties": {
			"path": {
				"type": "string",
				"description": "Absolute or relative file path to edit"
			},
			"edits": {
				"type": "array",
				"description": "One or more search-and-replace operations, each matched against the original file. Keep old_text as small as possible while still unique.",
				"items": {
					"type": "object",
					"properties": {
						"old_text": {
							"type": "string",
							"description": "Exact text to find (must match exactly including whitespace and be unique in the file unless replace_all is set)"
						},
						"new_text": {
							"type": "string",
							"description": "Replacement text"
						},
						"replace_all": {
							"type": "boolean",
							"description": "Replace all occurrences of old_text. Defaults to false (old_text must be unique)."
						}
					},
					"required": ["old_text", "new_text"]
				}
			}
		},
		"required": ["path", "edits"]
	}`),
}

// NewEditTool creates the built-in edit tool.
func NewEditTool(jail Jail, mq *MutationQueue, rt *ReadTracker) Tool {
	return Tool{
		Schema:  editSchema,
		Source:  "builtin",
		Emoji:   "✏️",
		Execute: makeEditExecutor(jail, mq, rt),
	}
}

// parseEditParams unmarshals edit parameters, tolerating two model quirks
// observed in the wild: sending edits as a JSON-encoded string instead of an
// array, and sending a single flat old_text/new_text pair at the top level
// instead of inside edits[].
func parseEditParams(params json.RawMessage) (EditParams, error) {
	var wire struct {
		Path       string          `json:"path"`
		Edits      json.RawMessage `json:"edits"`
		OldText    *string         `json:"old_text"`
		NewText    *string         `json:"new_text"`
		ReplaceAll bool            `json:"replace_all"`
	}
	if err := json.Unmarshal(params, &wire); err != nil {
		return EditParams{}, err
	}

	p := EditParams{Path: wire.Path}

	if len(wire.Edits) > 0 {
		raw := wire.Edits
		// Some models double-encode the array as a JSON string.
		var asString string
		if err := json.Unmarshal(raw, &asString); err == nil {
			raw = json.RawMessage(asString)
		}
		if err := json.Unmarshal(raw, &p.Edits); err != nil {
			return EditParams{}, fmt.Errorf("invalid edits: %w", err)
		}
	}

	// A flat old_text/new_text pair at the top level becomes a single edit.
	if wire.OldText != nil && wire.NewText != nil {
		p.Edits = append(p.Edits, EditAction{
			OldText:    *wire.OldText,
			NewText:    *wire.NewText,
			ReplaceAll: wire.ReplaceAll,
		})
	}

	return p, nil
}

func makeEditExecutor(jail Jail, mq *MutationQueue, rt *ReadTracker) Executor {
	cwd := jail.Root
	return func(ctx context.Context, params json.RawMessage, _ UIBridge) (Result, error) {
		p, err := parseEditParams(params)
		if err != nil {
			return Result{Content: fmt.Sprintf("invalid parameters: %v", err), IsError: true}, nil
		}

		if len(p.Edits) == 0 {
			return Result{Content: "at least one edit is required", IsError: true}, nil
		}

		path := resolvePath(cwd, p.Path)

		if !jail.Confines(path) {
			return Result{Content: "path escapes working directory", IsError: true}, nil
		}

		// Enforce read-before-write check.
		if rt != nil {
			if err := rt.CheckRead(cwd, p.Path); err != nil {
				return Result{Content: err.Error(), IsError: true}, nil
			}
		}

		editCtx, cancel := context.WithTimeout(ctx, DefaultToolTimeout)
		defer cancel()

		var result Result
		err = runWithContext(editCtx, func() error {
			result = performEdit(path, p, mq)
			return nil
		})
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) {
				return Result{Content: fmt.Sprintf("edit timed out after %v", DefaultToolTimeout), IsError: true}, nil
			}
			return Result{Content: fmt.Sprintf("edit failed: %v", err), IsError: true}, nil
		}

		return result, nil
	}
}

// performEdit loads, mutates, and writes path according to the edits in p.
// Every failure is returned as a Result with IsError set, never a non-nil
// error, so the executor keeps a single error envelope.
func performEdit(path string, p EditParams, mq *MutationQueue) Result {
	// Check file size before reading to avoid OOM on large files.
	info, err := os.Stat(path)
	if err != nil {
		return Result{Content: fmt.Sprintf("error stating file: %v", err), IsError: true}
	}
	if info.Size() > maxReadBytes {
		return Result{Content: fmt.Sprintf("file too large to edit (%s > %s)", FormatSize(int(info.Size())), FormatSize(maxReadBytes)), IsError: true}
	}

	release := mq.Acquire(path)
	defer release()

	data, err := os.ReadFile(path)
	if err != nil {
		return Result{Content: fmt.Sprintf("error reading file: %v", err), IsError: true}
	}

	// Strip a UTF-8 BOM and normalise CRLF to LF before matching - the
	// model never includes an invisible BOM or carriage returns in
	// old_text. Both are restored on write.
	raw := string(data)
	bom := ""
	if strings.HasPrefix(raw, utf8BOM) {
		bom = utf8BOM
		raw = strings.TrimPrefix(raw, utf8BOM)
	}
	hadCRLF := strings.Contains(raw, "\r\n")
	content := strings.ReplaceAll(raw, "\r\n", "\n")

	newContent, err := applyEdits(content, p.Edits)
	if err != nil {
		errorKind := "invalid_arguments"
		if errors.Is(err, errOldTextNotFound) {
			errorKind = "stale_edit"
		}
		return Result{
			Content:   err.Error() + "; no edits were written; reread the smallest affected range before retrying",
			IsError:   true,
			ErrorKind: errorKind,
		}
	}
	if newContent == content {
		return Result{Content: fmt.Sprintf("no changes made to %s: the edits produced identical content", path), IsError: true}
	}

	if hadCRLF {
		newContent = strings.ReplaceAll(newContent, "\n", "\r\n")
	}

	if err := fsutil.WriteFileAtomic(path, []byte(bom+newContent), 0o644); err != nil {
		return Result{Content: fmt.Sprintf("error writing file: %v", err), IsError: true}
	}

	return Result{
		Content: fmt.Sprintf("applied %d edit(s) to %s", len(p.Edits), path),
		Details: DiffDetails{Path: path, OldContent: content, NewContent: newContent},
	}
}

const utf8BOM = "\ufeff"

// editSpan is a resolved replacement range in the original content.
type editSpan struct {
	start, end int    // byte offsets in the original content
	repl       string // replacement text
	editIdx    int    // index of the edit that produced this span (for errors)
}

// applyEdits applies every edit against the original content in one pass,
// or none on any error. Overlapping edits are an error.
func applyEdits(content string, edits []EditAction) (string, error) {
	var spans []editSpan

	for i, edit := range edits {
		if edit.OldText == "" {
			return "", fmt.Errorf("edit %d: old_text must not be empty", i+1)
		}
		if edit.OldText == edit.NewText {
			return "", fmt.Errorf("edit %d: old_text and new_text are identical", i+1)
		}

		editSpans, err := resolveEditSpans(content, edit, i)
		if err != nil {
			return "", err
		}
		spans = append(spans, editSpans...)
	}

	if err := checkSpansOverlap(spans); err != nil {
		return "", err
	}

	return renderSpans(content, spans), nil
}

// resolveEditSpans finds an edit's spans: exact match first, then ignoring
// trailing whitespace.
func resolveEditSpans(content string, edit EditAction, i int) ([]editSpan, error) {
	matches := indexAll(content, edit.OldText)

	if edit.ReplaceAll {
		if len(matches) == 0 {
			matches = fuzzyIndexAll(content, edit.OldText)
		}
		if len(matches) == 0 {
			return nil, editNotFoundError(i, content, edit.OldText)
		}
		spans := make([]editSpan, 0, len(matches))
		for _, m := range matches {
			spans = append(spans, editSpan{start: m[0], end: m[1], repl: edit.NewText, editIdx: i})
		}
		return spans, nil
	}

	switch len(matches) {
	case 1:
		return []editSpan{{start: matches[0][0], end: matches[0][1], repl: edit.NewText, editIdx: i}}, nil
	case 0:
		fuzzy := fuzzyIndexAll(content, edit.OldText)
		switch len(fuzzy) {
		case 1:
			return []editSpan{{start: fuzzy[0][0], end: fuzzy[0][1], repl: edit.NewText, editIdx: i}}, nil
		case 0:
			return nil, editNotFoundError(i, content, edit.OldText)
		default:
			return nil, editAmbiguousError(i, len(fuzzy))
		}
	default:
		return nil, editAmbiguousError(i, len(matches))
	}
}

// checkSpansOverlap sorts spans by start offset and rejects any that overlap.
func checkSpansOverlap(spans []editSpan) error {
	sort.Slice(spans, func(a, b int) bool { return spans[a].start < spans[b].start })

	for i := 1; i < len(spans); i++ {
		if spans[i].start < spans[i-1].end {
			return fmt.Errorf(
				"edits %d and %d overlap in the file; merge them into a single edit",
				spans[i-1].editIdx+1, spans[i].editIdx+1,
			)
		}
	}
	return nil
}

// renderSpans applies non-overlapping spans (already sorted by start) to
// content in one pass.
func renderSpans(content string, spans []editSpan) string {
	var b strings.Builder
	cursor := 0
	for _, s := range spans {
		b.WriteString(content[cursor:s.start])
		b.WriteString(s.repl)
		cursor = s.end
	}
	b.WriteString(content[cursor:])
	return b.String()
}

// errOldTextNotFound marks an edit whose old_text is not in the file. The
// executor maps it to the stale_edit error kind.
var errOldTextNotFound = errors.New("old_text not found in file")

func editNotFoundError(idx int, content, oldText string) error {
	base := fmt.Errorf("edit %d: %w; it must match exactly, including whitespace and indentation", idx+1, errOldTextNotFound)
	if hint := nearestMatchHint(content, oldText); hint != "" {
		return fmt.Errorf("%w\n%s", base, hint)
	}
	return base
}

// nearestMatchHint quotes the file's text where a failed old_text most likely
// belongs, matched on its first non-blank line ignoring indentation.
func nearestMatchHint(content, oldText string) string {
	var anchor string
	wantLines := strings.Split(oldText, "\n")
	for _, l := range wantLines {
		if t := strings.TrimSpace(l); t != "" {
			anchor = t
			break
		}
	}
	if anchor == "" {
		return ""
	}

	lines := strings.Split(content, "\n")
	for i, l := range lines {
		if strings.TrimSpace(l) != anchor {
			continue
		}
		end := min(i+len(wantLines), len(lines))
		return fmt.Sprintf(
			"nearest match is at line %d; the file actually contains:\n%s",
			i+1, strings.Join(lines[i:end], "\n"),
		)
	}
	return ""
}

func editAmbiguousError(idx, occurrences int) error {
	return fmt.Errorf("edit %d: old_text appears %d times in file; add surrounding context to make it unique, or set replace_all", idx+1, occurrences)
}

// indexAll returns the [start, end) offsets of every non-overlapping
// occurrence of needle in content.
func indexAll(content, needle string) [][2]int {
	var out [][2]int
	for from := 0; ; {
		i := strings.Index(content[from:], needle)
		if i < 0 {
			return out
		}
		start := from + i
		out = append(out, [2]int{start, start + len(needle)})
		from = start + len(needle)
	}
}

// fuzzyIndexAll matches needle against content with trailing whitespace
// stripped from every line of both, returning spans in the ORIGINAL content.
// Only trailing-whitespace differences are forgiven; everything else must
// still match exactly.
func fuzzyIndexAll(content, needle string) [][2]int {
	strippedNeedle := stripTrailingWhitespace(needle)
	if strippedNeedle == "" {
		return nil
	}

	strippedContent, offsets := buildStrippedIndex(content)

	var out [][2]int
	for _, m := range indexAll(strippedContent, strippedNeedle) {
		start := offsets[m[0]]
		end := len(content)
		if m[1] < len(offsets) {
			end = offsets[m[1]]
		}
		out = append(out, [2]int{start, end})
	}
	return out
}

func stripTrailingWhitespace(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		lines[i] = strings.TrimRight(line, " \t")
	}
	return strings.Join(lines, "\n")
}

// buildStrippedIndex returns content with trailing whitespace stripped from
// every line, plus a per-character map from stripped offsets back to offsets
// in the original content.
func buildStrippedIndex(content string) (string, []int) {
	var b strings.Builder
	b.Grow(len(content))
	offsets := make([]int, 0, len(content))

	lines := strings.Split(content, "\n")
	pos := 0
	for i, line := range lines {
		stripped := strings.TrimRight(line, " \t")
		for j := range len(stripped) {
			offsets = append(offsets, pos+j)
		}
		b.WriteString(stripped)
		if i < len(lines)-1 {
			offsets = append(offsets, pos+len(line)) // the newline
			b.WriteByte('\n')
		}
		pos += len(line) + 1
	}
	return b.String(), offsets
}
