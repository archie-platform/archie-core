package chat

import (
	"context"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/chat/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

// chatToolName is what a tool name is in a switch request: the name the model
// sees, which is letters, digits, underscores and hyphens.
var chatToolName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,119}$`)

// ChatTool is one tool chat can offer, with whether an administrator switched
// it off.
type ChatTool struct {
	Name        string `json:"name"`
	Description string `json:"description,omitzero"`
	Disabled    bool   `json:"disabled"`
	// Editable says whether the caller may switch the tool off or on.
	Editable   bool       `json:"editable"`
	DisabledBy string     `json:"disabled_by,omitzero"`
	DisabledAt *time.Time `json:"disabled_at,omitzero"`
}

type chatToolsBody struct {
	Tools []ChatTool `json:"tools"`
}

type setChatToolInput struct {
	Name string `path:"name" maxLength:"120"`
	Body struct {
		Disabled bool `json:"disabled" doc:"True switches the tool off for chat; false offers it again"`
	}
}

// listChatTools lists the tools chat can offer and the ones switched off,
// including a tool switched off before its connector was removed so it can be
// switched back on.
func (m *Module) listChatTools(ctx context.Context, _ *struct{}) (*httpapi.Reply[chatToolsBody], error) {
	rows, err := m.store.DisabledTools(ctx, m.orgID)
	if err != nil {
		m.log.ErrorContext(ctx, "list switched-off chat tools", "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't read the chat tools")
	}
	described := m.describedTools(ctx)
	editable := m.canSwitchTools(ctx)
	byName := make(map[string]ChatTool, len(described)+len(rows))
	for name, description := range described {
		byName[name] = ChatTool{Name: name, Description: description, Editable: editable}
	}
	for _, row := range rows {
		tool := byName[row.Tool]
		at := row.DisabledAt
		tool.Name, tool.Disabled, tool.Editable = row.Tool, true, editable
		tool.DisabledBy, tool.DisabledAt = row.DisabledBy, &at
		byName[row.Tool] = tool
	}
	out := make([]ChatTool, 0, len(byName))
	for _, tool := range byName {
		out = append(out, tool)
	}
	slices.SortFunc(out, func(a, b ChatTool) int { return strings.Compare(a.Name, b.Name) })
	return httpapi.OK(chatToolsBody{Tools: out}), nil
}

// setChatTool switches a tool off for chat or offers it again, and answers
// with the tool's state after the change.
func (m *Module) setChatTool(ctx context.Context, in *setChatToolInput) (*httpapi.Reply[ChatTool], error) {
	if !chatToolName.MatchString(in.Name) {
		return nil, huma.NewError(http.StatusBadRequest, "a chat tool name is letters, digits, underscores and hyphens")
	}
	by, err := caller(ctx)
	if err != nil {
		return nil, err
	}
	row, err := m.store.SetToolDisabled(ctx, m.orgID, in.Name, in.Body.Disabled, by)
	if err != nil {
		m.log.ErrorContext(ctx, "switch a chat tool", "tool", in.Name, "disabled", in.Body.Disabled, "error", err)
		return nil, huma.NewError(http.StatusInternalServerError, "couldn't switch the chat tool")
	}
	tool := ChatTool{
		Name: row.Tool, Description: m.describedTools(ctx)[row.Tool], Disabled: in.Body.Disabled, Editable: true,
	}
	if in.Body.Disabled {
		at := row.DisabledAt
		tool.DisabledBy, tool.DisabledAt = row.DisabledBy, &at
	}
	return httpapi.OK(tool), nil
}

// describedTools names every tool chat could offer, by the name the model
// sees, with what it says it does.
func (m *Module) describedTools(ctx context.Context) map[string]string {
	d, ok := m.uses()
	if !ok {
		return map[string]string{}
	}
	out := map[string]string{}
	if d.Toolbox != nil {
		for _, decl := range d.Toolbox.Declarations(ctx) {
			if decl.Privileged.ProhibitedInChat() {
				continue
			}
			out[toolName(decl.Connector, decl.Name)] = decl.Description
		}
	}
	for _, b := range m.builtins(d, store.Turn{}) {
		out[b.tool.Name] = b.tool.Description
	}
	return out
}

// canSwitchTools reports whether the caller may switch a chat tool off, using
// the same decision the control-plane route makes.
func (m *Module) canSwitchTools(ctx context.Context) bool {
	p, ok := governance.PrincipalFromContext(ctx)
	if !ok {
		return false
	}
	d, ok := m.uses()
	if !ok || d.Access == nil {
		return false
	}
	decision := d.Access.Authorize(ctx, p, governance.ActionUpdate, governance.Resource{Kind: governance.KindSettings, Org: p.Org}, governance.AccessContext{})
	return decision.Allowed
}
