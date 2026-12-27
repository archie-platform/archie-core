workflow({
  description: "Plans, implements, gates, commits, and opens a pull request for a well-understood repository change.",
  inputs: {
    repository: { type: "object", required: true },
    issue_body: { type: "string" },
    issue_url: { type: "string" },
    plan: { type: "string" },
  },
  repository: "required",
  uses: {
    sandbox: true,
    repo: ["prepare", "gate", "commit", "open_pr"],
  },
}, async (inputs) => {
  await tools.repo_prepare({ id: "prepare", branch: "fresh", tooling: true });
  await tools.repo_gate({ id: "baseline", repair: true });
  const planMission = inputs.plan
    ? "__IMPLEMENT_PLAN_MISSION__" + "\n\n<approved_plan>\n" + inputs.plan + "\n</approved_plan>"
    : "__IMPLEMENT_PLAN_MISSION__";
  const plan = await tools.sandbox({
    id: "plan",
    read_only: true,
    mission: planMission,
    result: {
      type: "object",
      additionalProperties: false,
      properties: {
        summary: {
          type: "string",
          description: "Concrete implementation plan: files to touch, approach, acceptance criteria, and tests.",
        },
        blocked: {
          type: "boolean",
          description: "true if the task is too vague or too large for one pull request.",
        },
      },
      required: ["summary"],
    },
  });
  if (plan.result.blocked) {
    await tools.finish({ id: "blocked", status: "parked", detail: plan.result.summary });
    return;
  }
  const build = await tools.sandbox({
    id: "build",
    mission: "__IMPLEMENT_BUILD_MISSION__" + "\n\n<plan>\n" + plan.result.summary + "\n</plan>",
    extra_rules: "Files matching the repository's protected suffixes (such as generated code) must not be edited directly; edit their sources instead and let the gate regenerate them. Do not run git: Archie commits and pushes for you.",
    result: {
      type: "object",
      additionalProperties: false,
      properties: {
        summary: {
          type: "string",
          description: "Pull request summary: what changed, why, and how it was verified.",
        },
      },
      required: ["summary"],
    },
  });
  await tools.repo_gate({ id: "verify", expect: "pass" });
  const title = inputs.repository.title || "Implement change";
  const committed = await tools.repo_commit({
    id: "commit",
    message: `${title} (archie)`,
    reference: "Implements",
    push: true,
    if_empty: "complete",
  });
  if (!committed.committed) {
    return;
  }
  await tools.repo_open_pr({
    id: "open-pr",
    title,
    body: build.result.summary,
  });
});
