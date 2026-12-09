//go:build !linux

package main

import "errors"

func runSetup(_ []string) error {
	return errors.New("system directory setup is supported on Linux only")
}
