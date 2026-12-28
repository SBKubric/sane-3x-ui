// fleet-report sends one opt-in pending heartbeat to the disposable Linux lab.
package main

import (
	"context"
	"os"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/coinman-dev/3ax-ui/v2/managed/neutral"
)

const (
	invalidArguments = "fleet-report: invalid arguments\n"
	reportFailed     = "fleet-report: report failed\n"
	originPrefix     = "https://127.0.0.1:"
)

// C0 UUID grammar, also checked by neutral.Report. At the CLI boundary an
// invalid UUID is a usage error, even if credentials are missing or unsafe.
var nodeIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type options struct {
	dir    string
	origin string
	nodeID string
}

func parseArgs(args []string) (options, bool) {
	if len(args) != 6 || args[0] != "--lab-dir" || args[2] != "--origin" || args[4] != "--node" {
		return options{}, false
	}
	dir, origin, nodeID := args[1], args[3], args[5]
	// The protocol uses an absolute Linux path on all builds. Do not silently
	// normalize symlink-sensitive components before the filesystem checks.
	if !path.IsAbs(dir) || path.Clean(dir) != dir || strings.IndexByte(dir, 0) >= 0 || !nodeIDPattern.MatchString(nodeID) {
		return options{}, false
	}
	port, ok := strings.CutPrefix(origin, originPrefix)
	if !ok || port == "" {
		return options{}, false
	}
	p, err := strconv.ParseUint(port, 10, 16)
	if err != nil || p == 0 || strconv.FormatUint(p, 10) != port {
		return options{}, false
	}
	return options{dir, origin, nodeID}, true
}

func run(args []string) int {
	opts, ok := parseArgs(args)
	if !ok {
		_, _ = os.Stderr.WriteString(invalidArguments)
		return 2
	}
	if cfg := loadClientTLS(opts.dir); cfg != nil {
		offer := neutral.Offer{ProtocolVersions: []string{"1"}}
		if neutral.Report(context.Background(), opts.origin, cfg, opts.nodeID, offer) == nil {
			if _, err := os.Stdout.WriteString("ACCEPTED\n"); err == nil {
				return 0
			}
		}
	}
	_, _ = os.Stderr.WriteString(reportFailed)
	return 1
}

func main() { os.Exit(run(os.Args[1:])) }
