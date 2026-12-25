//go:build !linux

package assignment

import (
	"errors"
	"os"
)

func lockExclusive(*os.File) error {
	return errors.ErrUnsupported
}
