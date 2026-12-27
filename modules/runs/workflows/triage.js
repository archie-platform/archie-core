workflow({
  description: "Classifies a raised issue, labels it, and routes it to the right workflow.",
  inputs: {
    repository: { type: "object", required: true },
    issue_body: { type: "string" },
    issue_url: { type: "string" },
  },
  repository: "optional",
  uses: {
    read_only_agents: ["default"],
    actions: ["github:add_labels", "github:comment_issue"],
    workflows: ["implement", "tdd", "feasibility"],
  },
}, async (inputs) => {
  const classified = await tools.agent({
    id: "classify",
    read_only: true,
    mission: "__TRIAGE_MISSION__" + "\n\nReturn your result exactly once, then finish.",
    result: {
      type: "object",
      properties: {
        needs_code_change: {
          type: "boolean",
          description: "false: nothing to build, close it. true: route to a workflow that builds something.",
        },
        workflow: {
          type: "string",
          enum: ["implement", "tdd", "feasibility"],
          description: "Which workflow fits best. Required when needs_code_change is true; omit it otherwise.",
        },
        labels: {
          type: "array",
          minItems: 1,
          maxItems: 3,
          items: { type: "string", minLength: 1 },
          description: "The labels the issue should carry, as names the repository already uses where they fit.",
        },
        reasons: {
          type: "string",
          description: "The rationale, written for the person who filed the issue.",
        },
      },
      required: ["needs_code_change", "labels", "reasons"],
      if: { properties: { needs_code_change: { const: true } } },
      then: { required: ["workflow"] },
    },
  });
  const r = classified.result;
  const repo = inputs.repository;
  await tools.action({
    id: "label",
    connector: "github",
    name: "add_labels",
    input: {
      owner: repo.owner,
      repo: repo.repo,
      number: repo.issue_number,
      labels: r.labels,
    },
  });
  if (r.needs_code_change) {
    await tools.action({
      id: "tell-change",
      connector: "github",
      name: "comment_issue",
      input: {
        owner: repo.owner,
        repo: repo.repo,
        number: repo.issue_number,
        body: `Triaged: this needs a code change, and ${r.workflow} is the workflow for it.\n\n${r.reasons}`,
      },
    });
    await tools.handoff({
      id: "route",
      workflow: r.workflow,
      detail: `triaged to ${r.workflow}: ${r.reasons}`,
    });
  } else {
    await tools.action({
      id: "tell-none",
      connector: "github",
      name: "comment_issue",
      input: {
        owner: repo.owner,
        repo: repo.repo,
        number: repo.issue_number,
        body: `Triaged: no code change is needed for this.\n\n${r.reasons}`,
      },
    });
    await tools.finish({ id: "done", detail: `triaged: ${r.reasons}` });
  }
});
