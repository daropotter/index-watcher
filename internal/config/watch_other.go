//go:build !linux

package config

import "context"

func watch(ctx context.Context, path string, onChange func()) error {
	return pollWatch(ctx, path, watchPollInterval, onChange)
}
