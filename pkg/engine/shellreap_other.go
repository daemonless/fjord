//go:build !freebsd && !linux

package engine

func reapShellByEnv(_, _ string, _ int) {}
