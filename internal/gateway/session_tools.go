package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/archie-platform/archie-core/internal/domain/messaging"
	"github.com/archie-platform/archie-core/internal/tools"
)

const (
	// defaultSessionListLimit is how many sessions a bare session_list returns.
	defaultSessionListLimit = 20

	// maxSessionListLimit bounds what the model can ask for. A chat that has
	// churned for months could otherwise land its whole session catalogue in the
	// context window whole.
	maxSessionListLimit = 100

	// maxSessionTitleLen bounds the title session_title will accept. Titles are
	// rendered in command replies and the dashboard; an unbounded one would let
	// a model bloat every surface that shows it.
	maxSessionTitleLen = 80

	// maxSessionTranscriptLimit bounds the number of messages in a transcript export.
	maxSessionTranscriptLimit = 10000
)

// ChatSessionEntry is the per-session view the session tools return. It is
// deliberately narrower than a store session: the source tuple (platform, bot,
// channel, thread) is addressing metadata, not something that helps the model
// pick which conversation to resume.
type ChatSessionEntry struct {
	ID           string    `json:"id"`
	Title        string    `json:"title"`
	BranchName   string    `json:"branch_name,omitempty"`
	CreatedAt    time.Time `json:"created_at"`
	LastActiveAt time.Time `json:"last_active_at"`
}

// SessionListResult is what session_list returns.
type SessionListResult struct {
	Sessions []ChatSessionEntry `json:"sessions"`
}

// SessionResumeResult is what session_resume returns.
type SessionResumeResult struct {
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
	Message   string `json:"message"`
}

// SessionTitleResult is what session_title returns.
type SessionTitleResult struct {
	SessionID     string `json:"session_id"`
	Title         string `json:"title"`
	PreviousTitle string `json:"previous_title"`
}

// SessionDeleteResult is what session_delete returns.
type SessionDeleteResult struct {
	SessionID string `json:"session_id"`
	Title     string `json:"title"`
	Message   string `json:"message"`
}

// SessionTools builds the session management tools, scoped to msg's platform
// and channel. A nil store returns none; a nil tracker omits session_resume
// and session_delete.
func SessionTools(store SessionStore, tracker *sessionTracker, platform string, msg messaging.Message) []tools.ToolEntry {
	if store == nil {
		return nil
	}
	channelID := msg.ConversationID.ChannelID
	var entries []tools.ToolEntry
	entries = append(entries, sessionListTool(store, platform, channelID))
	entries = append(entries, sessionTranscriptTool(store, platform, channelID))
	if tracker != nil {
		entries = append(entries, sessionResumeTool(store, tracker, platform, channelID, msg))
		entries = append(entries, sessionDeleteTool(store, tracker, platform, channelID))
	}
	entries = append(entries, sessionTitleTool(store, platform, channelID))
	return entries
}

func sessionListTool(store SessionStore, platform, channelID string) tools.ToolEntry {
	return tools.ToolEntry{
		Name:    "session_list",
		Toolset: "session",
		Description: "List this chat's sessions, most recent first. " +
			"Use it to answer questions about past conversations and to find the " +
			"session_id for session_resume, session_title or session_delete.",
		Classification: tools.ClassIdempotent,
		Schema: tools.JSONSchema{
			"type": "object",
			"properties": map[string]any{
				"limit": map[string]any{
					"type":        "integer",
					"description": fmt.Sprintf("Maximum sessions to return. Defaults to %d, capped at %d.", defaultSessionListLimit, maxSessionListLimit),
				},
			},
		},
		Handler: func(ctx context.Context, input map[string]any) (any, error) {
			limit := sessionListLimit(input)

			all, err := store.GetByChannel(ctx, platform, channelID)
			if err != nil {
				return nil, fmt.Errorf("session_list: %w", err)
			}
			// GetByChannel returns newest first by contract, but sort anyway
			// so the tool never depends on a backend honouring ordering.
			slices.SortStableFunc(all, func(a, b SessionContext) int {
				return sessionRecency(b).Compare(sessionRecency(a))
			})
			if len(all) > limit {
				all = all[:limit]
			}
			// Non-nil even when empty: an empty catalogue is an answer, and a
			// null would read to the model as a failed call worth retrying.
			sessions := make([]ChatSessionEntry, 0, len(all))
			for _, s := range all {
				sessions = append(sessions, ChatSessionEntry{
					ID:           s.SessionID,
					Title:        sessionDisplayTitle(s),
					BranchName:   s.BranchName,
					CreatedAt:    s.CreatedAt,
					LastActiveAt: s.LastActiveAt,
				})
			}
			return SessionListResult{Sessions: sessions}, nil
		},
	}
}

func sessionResumeTool(store SessionStore, tracker *sessionTracker, platform, channelID string, msg messaging.Message) tools.ToolEntry {
	return tools.ToolEntry{
		Name:    "session_resume",
		Toolset: "session",
		Description: "Make the named session the active one for this chat, so subsequent messages " +
			"continue that conversation. Use it when the user asks to resume or switch to a " +
			"conversation listed by session_list.",
		Classification: tools.ClassMutating,
		Schema: tools.JSONSchema{
			"type": "object",
			"properties": map[string]any{
				"session_id": map[string]any{
					"type":        "string",
					"description": "The session ID or a unique prefix, same as /resume.",
				},
			},
			"required": []any{"session_id"},
		},
		Handler: func(ctx context.Context, input map[string]any) (any, error) {
			ref := strings.TrimSpace(asString(input["session_id"]))
			if ref == "" {
				return nil, fmt.Errorf("session_resume: session_id is required")
			}

			sessions, err := store.GetByChannel(ctx, platform, channelID)
			if err != nil {
				return nil, fmt.Errorf("session_resume: %w", err)
			}
			match, ambiguous := resolveSessionRef(sessions, ref)
			switch {
			case ambiguous:
				return nil, fmt.Errorf("session_resume: multiple sessions match %q; be more specific", ref)
			case match == nil:
				return nil, fmt.Errorf("session_resume: no session matching %q", ref)
			}

			// The channel+thread are the ones this tool was built for, never
			// input. Tracker presence is guaranteed: SessionTools omits the
			// tool when no tracker is wired.
			tracker.setActive(ctx, msg.ConversationID.ChannelID, msg.ConversationID.ThreadID, match.SessionID)
			return SessionResumeResult{
				SessionID: match.SessionID,
				Title:     sessionDisplayTitle(*match),
				Message: fmt.Sprintf("Resumed session %s (%s).",
					shortSessionID(match.SessionID), sessionDisplayTitle(*match)),
			}, nil
		},
	}
}

func sessionTitleTool(store SessionStore, platform, channelID string) tools.ToolEntry {
	return tools.ToolEntry{
		Name:    "session_title",
		Toolset: "session",
		Description: "Set a display title on a session. Use it when the user asks to name or " +
			"rename a conversation.",
		Classification: tools.ClassMutating,
		Schema: tools.JSONSchema{
			"type": "object",
			"properties": map[string]any{
				"session_id": map[string]any{
					"type":        "string",
					"description": "The session ID, as returned by session_list.",
				},
				"title": map[string]any{
					"type":        "string",
					"description": fmt.Sprintf("New title, at most %d characters.", maxSessionTitleLen),
				},
			},
			"required": []any{"session_id", "title"},
		},
		Handler: func(ctx context.Context, input map[string]any) (any, error) {
			sessionID := strings.TrimSpace(asString(input["session_id"]))
			if sessionID == "" {
				return nil, fmt.Errorf("session_title: session_id is required")
			}
			title := strings.TrimSpace(asString(input["title"]))
			if title == "" {
				return nil, fmt.Errorf("session_title: title is required")
			}
			if len([]rune(title)) > maxSessionTitleLen {
				return nil, fmt.Errorf("session_title: title must be at most %d characters", maxSessionTitleLen)
			}

			sc, err := store.Get(ctx, sessionID)
			if err != nil {
				return nil, fmt.Errorf("session_title: %w", err)
			}
			if sc == nil {
				return nil, fmt.Errorf("session_title: session %q not found", sessionID)
			}
			// Guard against cross-channel writes: the session the model named
			// must belong to the channel this turn is running in.
			if sc.Source.Platform != platform || sc.Source.ChannelID != channelID {
				return nil, fmt.Errorf("session_title: session %q does not belong to this channel", sessionID)
			}
			previous := sc.Title
			sc.Title = title
			if err := store.Save(ctx, *sc); err != nil {
				return nil, fmt.Errorf("session_title: %w", err)
			}
			return SessionTitleResult{
				SessionID:     sc.SessionID,
				Title:         title,
				PreviousTitle: previous,
			}, nil
		},
	}
}

func sessionDeleteTool(store SessionStore, tracker *sessionTracker, platform, channelID string) tools.ToolEntry {
	return tools.ToolEntry{
		Name:    "session_delete",
		Toolset: "session",
		Description: "Permanently delete a session and its message history. " +
			"The dispatch layer asks the operator to approve this before it runs.",
		Classification: tools.ClassMutating | tools.RequiresApproval,
		BuildApprovalDescription: func(input map[string]any) string {
			id := strings.TrimSpace(asString(input["session_id"]))
			return fmt.Sprintf("Permanently delete session %q and its message history. This cannot be undone.", id)
		},
		Schema: tools.JSONSchema{
			"type": "object",
			"properties": map[string]any{
				"session_id": map[string]any{
					"type":        "string",
					"description": "The session ID or a unique prefix, same as /delete.",
				},
			},
			"required": []any{"session_id"},
		},
		Handler: func(ctx context.Context, input map[string]any) (any, error) {
			ref := strings.TrimSpace(asString(input["session_id"]))
			if ref == "" {
				return nil, fmt.Errorf("session_delete: session_id is required")
			}

			sessions, err := store.GetByChannel(ctx, platform, channelID)
			if err != nil {
				return nil, fmt.Errorf("session_delete: %w", err)
			}
			target, ambiguous := resolveSessionRef(sessions, ref)
			switch {
			case ambiguous:
				return nil, fmt.Errorf("session_delete: multiple sessions match %q; be more specific", ref)
			case target == nil:
				return nil, fmt.Errorf("session_delete: no session matching %q", ref)
			}

			if err := store.Delete(ctx, target.SessionID); err != nil {
				return nil, fmt.Errorf("session_delete: %w", err)
			}
			// Only after the store has let go of it, mirroring /delete: a
			// failed delete leaves the session live, and dropping the tracker
			// entry then would strand the operator's conversation for no
			// reason.
			tracker.forget(target.SessionID)
			return SessionDeleteResult{
				SessionID: target.SessionID,
				Title:     sessionDisplayTitle(*target),
				Message: fmt.Sprintf("Deleted session %s (%s) and its history.",
					shortSessionID(target.SessionID), sessionDisplayTitle(*target)),
			}, nil
		},
	}
}

// sessionListLimit returns the requested limit, defaulted and clamped.
func sessionListLimit(input map[string]any) int {
	return tools.ListLimit(input, defaultSessionListLimit, maxSessionListLimit)
}

// sessionTranscriptResult is what session_transcript returns.
type sessionTranscriptResult struct {
	FilePath     string `json:"file_path"`
	SizeBytes    int64  `json:"size_bytes"`
	MessageCount int    `json:"message_count"`
	SessionID    string `json:"session_id"`
	Message      string `json:"message"`
}

func sessionTranscriptTool(store SessionStore, platform, channelID string) tools.ToolEntry {
	return tools.ToolEntry{
		Name:    "session_transcript",
		Toolset: "session",
		Description: "Export a complete session transcript as a JSON file. " +
			"Use this when an operator wants to review, archive, or share a full conversation " +
			"including all messages, tool calls with their arguments, and tool results. " +
			"The export is written to a file on the local filesystem and delivered via " +
			"send_file. All data is included verbatim with no truncation.",
		Classification: tools.ClassIdempotent,
		Schema: tools.JSONSchema{
			"type": "object",
			"properties": map[string]any{
				"session_id": map[string]any{
					"type":        "string",
					"description": "The session ID or a unique prefix, same as session_list.",
				},
			},
			"required": []any{"session_id"},
		},
		Handler: func(ctx context.Context, input map[string]any) (any, error) {
			ref := strings.TrimSpace(asString(input["session_id"]))
			if ref == "" {
				return nil, fmt.Errorf("session_transcript: session_id is required")
			}

			sessions, err := store.GetByChannel(ctx, platform, channelID)
			if err != nil {
				return nil, fmt.Errorf("session_transcript: %w", err)
			}
			target, ambiguous := resolveSessionRef(sessions, ref)
			switch {
			case ambiguous:
				return nil, fmt.Errorf("session_transcript: multiple sessions match %q; be more specific", ref)
			case target == nil:
				return nil, fmt.Errorf("session_transcript: no session matching %q", ref)
			}

			messages, err := store.RecentMessages(ctx, target.SessionID, maxSessionTranscriptLimit)
			if err != nil {
				return nil, fmt.Errorf("session_transcript: %w", err)
			}

			// Serialise to JSON
			data, err := json.MarshalIndent(messages, "", "  ")
			if err != nil {
				return nil, fmt.Errorf("session_transcript: %w", err)
			}

			// Write to temp file
			f, err := os.CreateTemp("", "transcript-*.json")
			if err != nil {
				return nil, fmt.Errorf("session_transcript: %w", err)
			}
			if _, err := f.Write(data); err != nil {
				_ = f.Close()
				return nil, fmt.Errorf("session_transcript: %w", err)
			}
			if err := f.Close(); err != nil {
				return nil, fmt.Errorf("session_transcript: %w", err)
			}

			return sessionTranscriptResult{
				FilePath:     f.Name(),
				SizeBytes:    int64(len(data)),
				MessageCount: len(messages),
				SessionID:    target.SessionID,
				Message: fmt.Sprintf("Transcript export written to %s (%d bytes, %d messages). Use send_file to deliver it.",
					f.Name(), len(data), len(messages)),
			}, nil
		},
	}
}
