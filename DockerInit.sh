#!/bin/sh
set -eu
CGO_ENABLED=0 GOTOOLCHAIN=local exec go run ./tools/s01/dist.go docker "$@" build/bin
