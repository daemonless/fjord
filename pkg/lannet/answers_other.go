//go:build !linux && !freebsd

package lannet

import "context"

func Answers(context.Context, string, string) (held, checked bool) {
	return false, false
}

func CanCheck() bool { return false }
