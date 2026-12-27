package tools

// RegisterBuiltins registers all built-in tools into the given registry. The
// jail governs the file tools; the shell runs in jail.Root.
func RegisterBuiltins(reg *Registry, jail Jail) error {
	mq := NewMutationQueue()
	rt := NewReadTracker()

	builtins := []Tool{
		NewReadTool(jail, rt),
		NewWriteTool(jail, mq, rt),
		NewEditTool(jail, mq, rt),
		NewShellTool(jail.Root, mq),
		NewGrepTool(jail),
		NewFindTool(jail),
	}

	for _, tool := range builtins {
		if err := reg.Register(tool); err != nil {
			return err
		}
	}

	return nil
}

// RegisterReadOnlyBuiltins registers only the read-only built-in tools (read,
// grep and find) for sandboxed steps that must not modify the workspace or run
// arbitrary shell commands.
func RegisterReadOnlyBuiltins(reg *Registry, jail Jail) error {
	rt := NewReadTracker()
	builtins := []Tool{
		NewReadTool(jail, rt),
		NewGrepTool(jail),
		NewFindTool(jail),
	}
	for _, tool := range builtins {
		if err := reg.Register(tool); err != nil {
			return err
		}
	}
	return nil
}
