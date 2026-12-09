//go:build !linux

package runner

import "errors"

func validateCredentialRoot(string) error {
	return errors.New("shared runner credential isolation requires Linux noswap tmpfs")
}
