//go:build !linux || android

package labconfig

import "testing"

func TestUnsupportedPlatformFailsClosed(t *testing.T) {
	got, err := Load("/synthetic-path-canary")
	if got.TLS != nil || got.Bindings != nil || err == nil || err.Error() != "lab configuration is not supported on this platform" {
		t.Fatal("unsupported platform did not return its fixed error and an empty configuration")
	}
}
