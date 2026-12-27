workflow({
  description: "Assesses whether a feature request fits the repository, closes non-fits, or writes a design document for operator approval before handing off to implement.",
  inputs: {
    repository: { type: "object", required: true },
    issue_body: { type: "string" },
    issue_url: { type: "string" },
  },
  repository: "required",
  uses: {
    sandbox: true,
    repo: ["prepare"],
    actions: ["github:close_issue"],
    workflows: ["implement"],
  },
}, async (inputs) => {
  await tools.repo_prepare({ id: "prepare", branch: "fresh" });
  const assess = await tools.sandbox({
    id: "assess",
    read_only: true,
    mission: "__FEASIBILITY_ASSESS_MISSION__",
    result: {
      type: "object",
      additionalProperties: false,
      properties: {
        fit: {
          type: "boolean",
          description: "true: fits the project and is worth a PRD. false: close as won't-do.",
        },
        reasons: {
          type: "string",
          description: "The rationale, written for the person who filed the request.",
        },
      },
      required: ["fit", "reasons"],
    },
  });
  const repo = inputs.repository;
  if (!assess.result.fit) {
    await tools.action({
      id: "close-issue",
      connector: "github",
      name: "close_issue",
      input: {
        owner: repo.owner,
        repo: repo.repo,
        number: repo.issue_number,
      },
    });
    await tools.finish({
      id: "declined",
      status: "declined",
      detail: assess.result.reasons,
    });
    return;
  }
  const prd = await tools.sandbox({
    id: "prd",
    read_only: true,
    mission: "__FEASIBILITY_PRD_MISSION__" + "\n\n<assessment>\n" + assess.result.reasons + "\n</assessment>",
    result: {
      type: "object",
      additionalProperties: false,
      properties: {
        title: { type: "string", description: "What is being decided, in a few words." },
        problem: { type: "string", description: "The problem, in Markdown, grounded in the code you read." },
        solution: { type: "string", description: "The proposed solution, in Markdown. Include proposed signatures as fenced code." },
        files: {
          type: "array",
          description: "The files the change adds, modifies or deletes.",
          items: {
            type: "object",
            additionalProperties: false,
            properties: {
              path: { type: "string" },
              change: { type: "string", enum: ["added", "modified", "deleted"] },
              note: { type: "string", description: "How the change touches the file." },
            },
            required: ["path", "change"],
          },
        },
        acceptance: {
          type: "array",
          description: "Acceptance criteria, each independently checkable.",
          items: { type: "string" },
        },
        non_goals: {
          type: "array",
          description: "What this change explicitly does not do.",
          items: { type: "string" },
        },
        diff_estimate: {
          type: "string",
          description: "The estimated diff size, e.g. \"~40 lines across 2 files\".",
        },
        risks: {
          type: "array",
          description: "Risks and open questions the reader must weigh. Empty when there are none.",
          items: { type: "string" },
        },
      },
      required: ["title", "problem", "solution", "files", "acceptance", "non_goals", "diff_estimate"],
    },
  });
  await tools.approve_plan({
    id: "approve",
    document: prd.result,
    then: "implement",
  });
});
