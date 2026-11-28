//go:build !linux

package secretengine

import "testing"

func requireNamespaces(*testing.T) {}
