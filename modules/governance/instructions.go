package governance

import "context"

// Instructions returns empty organisation instructions. Standing organisation
// instructions were removed; keeping this method preserves deterministic
// replay of runs that recorded an org-instructions step.
func (*Module) Instructions(context.Context) (string, error) {
	return "", nil
}
