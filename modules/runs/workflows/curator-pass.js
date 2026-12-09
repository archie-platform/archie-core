workflow({
  description: "Reviews organisation systems and reports what needs a person's attention.",
  repository: "none",
  uses: {
    read_only_agents: ["default"],
  },
}, async () => {
  await tools.agent({
    id: "review",
    read_only: true,
    mission: "__CURATOR_MISSION__",
  });
});
