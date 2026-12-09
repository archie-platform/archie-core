package runs

import "testing"

// TestWorkflowsNamingAModel guards #2097's half of the rule: the alias a
// workflow relies on is the one its agent steps name, and an agent step that
// names none relies on the default. A check that matched the wrong text would
// either refuse a delete nothing depends on, or allow one that breaks a run.
func TestWorkflowsNamingAModel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		body  string
		alias string
		want  bool
	}{
		{
			name:  "a workflow naming the alias in uses.agents",
			body:  `workflow({ uses: { agents: ["fast"] } }, async () => { await tools.agent({ mission: "m", model: "fast" }); });`,
			alias: "fast",
			want:  true,
		},
		{
			name:  "a workflow naming another alias",
			body:  `workflow({ uses: { agents: ["careful"] } }, async () => {});`,
			alias: "fast",
		},
		{
			name:  "a workflow naming default matches empty alias",
			body:  `workflow({ uses: { agents: ["default"] } }, async () => {});`,
			alias: "",
			want:  true,
		},
		{
			name:  "a sandbox workflow without agents relies on default",
			body:  `workflow({ uses: { sandbox: true } }, async () => {});`,
			alias: "",
			want:  true,
		},
		{
			name:  "a workflow with no agent uses relies on no model",
			body:  `workflow({ repository: "none" }, async () => { await tools.notify({ title: "t" }); });`,
			alias: "",
		},
		{
			name:  "an alias that only shares a prefix is another model",
			body:  `workflow({ uses: { agents: ["faster"] } }, async () => {});`,
			alias: "fast",
		},
		{
			name:  "a body that isn't a workflow names nothing",
			body:  "not a workflow",
			alias: "fast",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := namesModel(t.Context(), tc.body, tc.alias); got != tc.want {
				t.Fatalf("namesModel(%q, %q) = %v, want %v", tc.body, tc.alias, got, tc.want)
			}
		})
	}
}
