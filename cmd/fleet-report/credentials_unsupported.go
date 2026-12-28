//go:build !linux || android

package main

import "crypto/tls"

// Do not attempt filesystem or network access on unsupported platforms.
func loadClientTLS(string) *tls.Config { return nil }
