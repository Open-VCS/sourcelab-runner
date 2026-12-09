//go:build !linux

package runner

import "errors"

func readKubeCredential(string, int64) ([]byte, error) {
	return nil, errors.New("Kubernetes runner controller is not supported on this platform")
}
func trimKubeBearer([]byte) string { return "" }
