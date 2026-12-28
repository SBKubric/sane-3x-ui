package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/enrollment/pgrepo"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/heartbeat"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/labconfig"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/labdb"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/neutralpeer"
	"github.com/SBKubric/sane-3x-ui/fleet/internal/control/neutralserver"
)

// serveLab never bootstraps the DB or creates a binding. Only a pre-provisioned
// neutral node can report, and both authority checks use the same repository.
func serveLab(dir string, stdout io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	cfg, err := labconfig.Load(dir)
	if err != nil {
		return err
	}
	// Startup cancellation must interrupt even a blocked driver read.
	// Once serving, leave sockets available through the HTTP drain.
	lifetime, stopSockets := context.WithCancel(context.Background())
	db, err := labPool(lifetime)
	if err != nil {
		stopSockets()
		return err
	}
	defer db.Close()
	defer stopSockets()
	err = verifyStartup(ctx, stopSockets, func(startup context.Context) error {
		return labdb.Verify(startup, db)
	})
	if err != nil {
		return err
	}
	repo := pgrepo.New(db)
	resolve, err := neutralpeer.New(repo, cfg.Bindings)
	if err != nil {
		return err
	}
	endpoint := heartbeat.New(enrollment.New(repo, time.Now), resolve)
	bounded := withReportTimeout(endpoint)
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	// This announces the bound address, not health. A client must complete mTLS
	// and receive a successful report response to demonstrate readiness.
	if _, err = fmt.Fprintf(stdout, "LISTEN https://%s\n", ln.Addr()); err != nil {
		_ = ln.Close()
		return err
	}
	return neutralserver.Serve(ctx, ln, cfg.TLS, bounded)
}

func withReportTimeout(endpoint http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		request, cancel := context.WithTimeout(r.Context(), 4*time.Second)
		defer cancel()
		// net/http fills the original request's Trailer at EOF. Share the
		// map before WithContext makes a shallow copy, even when the sender
		// did not declare the trailers in advance.
		if r.Trailer == nil {
			r.Trailer = make(http.Header)
		}
		endpoint.ServeHTTP(w, r.WithContext(request))
	})
}
