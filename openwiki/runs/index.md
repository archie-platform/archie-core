# Files

- [Agent execution: the in-process loop and the sandboxed agent](agent-execution.md) - How an agent step runs in the binary's own process and how a sandboxed agent step runs in an isolated sandbox that reaches Archie only through a per-run tool endpoint and the model provider, and why every model instruction is a file.
- [The durable run engine](engine.md)
- [Workflow definitions and the step vocabulary](workflow-vocabulary.md) - The workflow document the engine stores and validates, the twelve step types it can run, how references and conditions resolve, the switch and decide steps, and where WORKFLOWS.md is out of date against the code.
