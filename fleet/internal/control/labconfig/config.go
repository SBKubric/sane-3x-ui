// Package labconfig loads the explicit, private neutral-server lab fixture.
package labconfig

import (
	"crypto/tls"
	"errors"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
)

// Config holds the static TLS policy and pre-provisioned identities.
type Config struct {
	TLS      *tls.Config
	Bindings []enrollment.Identity
}

var (
	errDirectory = errors.New("invalid lab directory")
	errFile      = errors.New("invalid lab file")
	errBindings  = errors.New("invalid lab bindings")
	errTLS       = errors.New("invalid lab TLS material")
)

type labFiles struct {
	cert, key, clientCA, bindings []byte
}

// Load reads a lab fixture; on failure it returns no partial configuration.
func Load(dir string) (Config, error) {
	files, err := readLab(dir)
	if err != nil {
		return Config{}, err
	}
	bindings, ok := parseBindings(files.bindings)
	if !ok {
		return Config{}, errBindings
	}
	cfg, ok := loadTLS(files, time.Now())
	if !ok {
		return Config{}, errTLS
	}
	return Config{TLS: cfg, Bindings: bindings}, nil
}
