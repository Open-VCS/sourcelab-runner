//go:build !windows

package runner

func isNativeCleanupFailure(error) bool { return false }
