//go:build !linux

package host

import (
	"context"
	"errors"
	"os"
	"os/exec"
)

// confinedCommand refuses: extensions run only where their egress can be
// confined to the hosts the operator accepted.
func confinedCommand(context.Context, *os.File, []string, string) (*exec.Cmd, error) {
	return nil, errors.New("extensions need Linux network namespaces to confine their egress")
}

// namespacesAvailable refuses for the same reason: this platform has no
// namespace to confine an extension to.
func namespacesAvailable() error {
	return errors.New("extensions need Linux network namespaces to confine their egress")
}

func openCommand(ctx context.Context, binary *os.File, args []string) *exec.Cmd {
	//nolint:gosec // the binary is the host-verified one, named by its path.
	return exec.CommandContext(ctx, binary.Name(), args...)
}
