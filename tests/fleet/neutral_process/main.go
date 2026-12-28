//go:build fleet_neutral_process

package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

const runTimeout = 75 * time.Second

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, os.Args[1:], os.Getenv("FLEET_NEUTRAL_PROCESS_TEST"))
	cancel()
	if err != nil {
		fmt.Fprintln(os.Stderr, "neutral-process:", err)
		os.Exit(1)
	}
	fmt.Fprintln(os.Stdout, "PASS neutral process acceptance")
}

func run(ctx context.Context, args []string, marker string) (result error) {
	if marker != "1" {
		return errors.New("lab opt-in requires FLEET_NEUTRAL_PROCESS_TEST=1")
	}
	if err := validateInputs(args); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	if ctx.Err() != nil {
		return errors.New("fixture canceled before preflight")
	}
	db, err := findLabDB()
	if err != nil {
		return err
	}
	if err := db.preflight(ctx); err != nil {
		return err
	}

	dir, err := os.MkdirTemp("/tmp", "fleet-neutral-process-")
	if err != nil {
		return errors.New("could not create private synthetic fixture directory")
	}
	defer func() {
		if os.RemoveAll(dir) != nil {
			result = errors.Join(result, errors.New("could not remove private synthetic fixture directory"))
		}
		if result == nil && ctx.Err() != nil {
			result = errors.New("fixture deadline or cancellation")
		}
	}()
	f, err := generateFixture(dir)
	if err != nil {
		return err
	}
	row, err := fixtureRow(f.fingerprint)
	if err != nil {
		return err
	}
	// Arm deletion before attempting the insert; a failed psql exit does not
	// prove a transaction did not commit. The deletion never targets a row
	// without this run's generated enrolled fingerprint and fixed identity.
	defer func() {
		cleanup := context.Background()
		result = errors.Join(result, db.expect(cleanup, "delete owned synthetic node", guardedSQL(row.cleanupSQL()), "t\n"))
		result = errors.Join(result, db.expect(cleanup, "verify synthetic node removal from a fresh connection", guardedSQL(row.absentSQL()), "t\n"))
	}()
	if err := db.expect(ctx, "insert only into an empty node table", guardedSQL(row.insertSQL()), "1\n"); err != nil {
		return err
	}
	if err := db.expect(ctx, "read back committed pending binding before start", guardedSQL(row.readbackSQL(false)), "t\n"); err != nil {
		return err
	}

	var service *fleetProcess
	start := func() (string, error) {
		service, err = startFleet(args[0], f.serverDir)
		if err != nil {
			return "", err
		}
		return service.awaitOrigin(ctx)
	}
	stop := func(origin string) error {
		p := service
		service = nil
		if err := p.stop(); err != nil {
			return err
		}
		return expectListenerClosed(origin)
	}
	defer func() {
		if service != nil {
			result = errors.Join(result, at("fleet teardown", service.stop()))
		}
	}()

	origin, err := start()
	if err != nil {
		return at("first start", err)
	}
	if err := runReport(ctx, args[1], f.reportDir, origin, nodeID, true); err != nil {
		return at("first real report", err)
	}
	if err := runReport(ctx, args[1], f.reportDir, origin, foreignNodeID, false); err != nil {
		return at("report for foreign node", err)
	}
	if err := expectHTTPDenial(ctx, origin, f.trustedTLS, foreignNodeID, http.StatusForbidden, "SCOPE_DENIED"); err != nil {
		return at("foreign node scope probe", err)
	}
	if err := runReport(ctx, args[1], f.untrustedDir, origin, nodeID, false); err != nil {
		return at("report with untrusted leaf", err)
	}
	if err := expectUntrustedClientAlert(ctx, origin, f.untrustedTLS); err != nil {
		return at("untrusted leaf TLS probe", err)
	}
	if err := db.expect(ctx, "pending binding unchanged after first report and denials", guardedSQL(row.readbackSQL(false)), "t\n"); err != nil {
		return err
	}
	if err := stop(origin); err != nil {
		return at("first SIGTERM before restart", err)
	}

	origin, err = start()
	if err != nil {
		return at("restart with the same database and files", err)
	}
	if err := runReport(ctx, args[1], f.reportDir, origin, nodeID, true); err != nil {
		return at("real report after restart", err)
	}
	if err := db.expect(ctx, "commit revocation of exact pending binding", guardedSQL(row.revokeSQL()), "1\n"); err != nil {
		return err
	}
	if err := db.expect(ctx, "read back committed revocation from a fresh connection", guardedSQL(row.readbackSQL(true)), "t\n"); err != nil {
		return err
	}
	if err := runReport(ctx, args[1], f.reportDir, origin, nodeID, false); err != nil {
		return at("report after revocation on the running fleet", err)
	}
	if err := expectHTTPDenial(ctx, origin, f.trustedTLS, nodeID, http.StatusUnauthorized, "UNAUTHENTICATED"); err != nil {
		return at("revoked binding probe over still-trusted TLS", err)
	}
	return at("final SIGTERM", stop(origin))
}

func at(phase string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%s: %w", phase, err)
}

func validateInputs(args []string) error {
	if len(args) != 2 {
		return errors.New("expected two absolute executable paths (fleet and fleet-report)")
	}
	server, report := executable(args[0]), executable(args[1])
	switch {
	case server == nil:
		return errors.New("fleet input must be an absolute regular executable")
	case report == nil:
		return errors.New("fleet-report input must be an absolute regular executable")
	case os.SameFile(server, report):
		return errors.New("fleet and fleet-report must be distinct executables")
	default:
		return nil
	}
}

func executable(path string) os.FileInfo {
	if !filepath.IsAbs(path) {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return nil
	}
	return info
}
