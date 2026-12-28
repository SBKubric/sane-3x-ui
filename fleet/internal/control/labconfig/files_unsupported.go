//go:build !linux || android

package labconfig

import "errors"

func readLab(string) (labFiles, error) {
	return labFiles{}, errors.New("lab configuration is not supported on this platform")
}
