workflow({
  description: "Analyses a bug, reproduces it with a failing test, fixes it without editing tests, gates, commits, and opens a pull request.",
  inputs: {
    repository: { type: "object", required: true },
    issue_body: { type: "string" },
    issue_url: { type: "string" },
  },
  repository: "required",
  uses: {
    sandbox: true,
    repo: ["prepare", "gate", "commit", "open_pr"],
  },
}, async (inputs) => {
  await tools.repo_prepare({ id: "prepare", branch: "fresh", tooling: true });
  await tools.repo_gate({ id: "baseline", repair: true });
  const analyse = await tools.sandbox({
    id: "analyse",
    read_only: true,
    mission: "__TDD_ANALYSE_MISSION__",
    result: {
      type: "object",
      additionalProperties: false,
      properties: {
        summary: {
          type: "string",
          description: "Root cause (file and function), trigger conditions, expected vs actual behaviour, and repro test cases.",
        },
        blocked: {
          type: "boolean",
          description: "true if a plausible root cause cannot be located.",
        },
      },
      required: ["summary"],
    },
  });
  if (analyse.result.blocked) {
    await tools.finish({ id: "blocked", status: "parked", detail: analyse.result.summary });
    return;
  }
  await tools.sandbox({
    id: "repro",
    mission: "__TDD_REPRO_MISSION__" + "\n\n<analysis>\n" + analyse.result.summary + "\n</analysis>",
    extra_rules: "Do not touch non-test files. Do not run git: Archie commits and pushes for you.",
    result: {
      type: "object",
      additionalProperties: false,
      properties: {
        summary: {
          type: "string",
          description: "Which failing tests capture the bug.",
        },
      },
      required: ["summary"],
    },
  });
  await tools.repo_gate({ id: "proof", expect: "test-failure" });
  await tools.repo_commit({
    id: "commit-repro",
    message: "test: failing repro",
    reference: "Refs",
  });
  const fix = await tools.sandbox({
    id: "fix",
    protect_tests: true,
    mission: "__TDD_FIX_MISSION__" + "\n\n<analysis>\n" + analyse.result.summary + "\n</analysis>",
    extra_rules: "The repro tests written earlier are the bug's specification. Test files are write-protected in this step; make them pass by fixing the code they exercise. Do not run git: Archie commits and pushes for you.",
    result: {
      type: "object",
      additionalProperties: false,
      properties: {
        summary: {
          type: "string",
          description: "Pull request summary: root cause, the fix, and verification.",
        },
      },
      required: ["summary"],
    },
  });
  await tools.repo_gate({ id: "verify", expect: "pass" });
  const title = inputs.repository.title || "Fix bug";
  await tools.repo_commit({
    id: "commit-fix",
    message: `fix: ${title} (archie)`,
    reference: "Fixes",
    push: true,
  });
  await tools.repo_open_pr({
    id: "open-pr",
    title: `fix: ${title}`,
    body: fix.result.summary,
  });
});
