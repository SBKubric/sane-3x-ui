//go:build fleet_neutral_process

package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	maxChildOutput  = 1024
	childWaitDelay  = time.Second
	startupTimeout  = 8 * time.Second
	shutdownTimeout = 4 * time.Second
	reportTimeout   = 7 * time.Second
)

func childEnv() []string {
	return []string{"PATH=/usr/lib/postgresql/17/bin:/usr/local/bin:/usr/bin:/bin", "HOME=/nonexistent", "LC_ALL=C"}
}

// Drain untrusted output while holding at most maxChildOutput bytes, and never
// return a write error that might accidentally cause the child to exit early.
type outputCapture struct {
	mu       sync.Mutex
	data     []byte
	overflow bool
	ready    chan struct{} // optional notification of a line or an overflow
	notified bool
}

func (o *outputCapture) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	n := min(len(p), maxChildOutput-len(o.data))
	o.data = append(o.data, p[:n]...)
	o.overflow = o.overflow || n != len(p)
	if o.ready != nil && !o.notified && (o.overflow || bytes.IndexByte(p[:n], '\n') >= 0) {
		o.notified = true
		close(o.ready)
	}
	return len(p), nil
}

func (o *outputCapture) snapshot() (string, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return string(o.data), o.overflow
}

func parseListen(line string) (string, bool) {
	const prefix = "LISTEN https://" + loopback + ":"
	port, ok := strings.CutPrefix(line, prefix)
	if !ok || !strings.HasSuffix(port, "\n") {
		return "", false
	}
	port = strings.TrimSuffix(port, "\n")
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
		return "", false
	}
	return "https://" + loopback + ":" + port, true
}

type fleetProcess struct {
	cmd          *exec.Cmd
	out          outputCapture
	done         chan struct{}
	waitErr      error // published by closing done
	announcement string
}

func startFleet(binary, dir string) (*fleetProcess, error) {
	// Lifecycle is owned by stop: canceling the run must not turn SIGTERM into
	// an automatic SIGKILL before the process has had a chance to drain.
	cmd := exec.Command(binary, "serve", "--lab-dir", dir)
	p := &fleetProcess{cmd: cmd, done: make(chan struct{}), out: outputCapture{ready: make(chan struct{})}}
	cmd.Env, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = childEnv(), &p.out, io.Discard, childWaitDelay
	if cmd.Start() != nil {
		return nil, errors.New("could not start fleet serve")
	}
	go func() {
		p.waitErr = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

func (p *fleetProcess) awaitOrigin(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	select {
	case <-p.done:
		return "", errors.New("fleet serve exited before becoming reachable")
	case <-ctx.Done():
		return "", errors.New("fleet LISTEN deadline or cancellation")
	case <-p.out.ready:
	}
	line, overflow := p.out.snapshot()
	origin, ok := parseListen(line)
	if overflow || !ok {
		return "", errors.New("fleet did not publish exactly one canonical loopback LISTEN line")
	}
	p.announcement = line
	return origin, nil
}

func (p *fleetProcess) stop() error {
	signaled := p.cmd.Process.Signal(syscall.SIGTERM) == nil
	timer := time.NewTimer(shutdownTimeout)
	defer timer.Stop()
	select {
	case <-p.done:
		if !signaled || p.waitErr != nil {
			return errors.New("fleet did not exit successfully after SIGTERM")
		}
		if line, overflow := p.out.snapshot(); p.announcement != "" && (overflow || line != p.announcement) {
			return errors.New("fleet wrote unexpected stdout after LISTEN")
		}
		return nil
	case <-timer.C:
		_ = p.cmd.Process.Kill()
	}
	forced := time.NewTimer(2 * childWaitDelay)
	defer forced.Stop()
	select {
	case <-p.done:
		return errors.New("fleet SIGTERM deadline; forced shutdown attempted")
	case <-forced.C:
		return errors.New("fleet SIGTERM deadline; child was not reaped after forced shutdown")
	}
}

func runReport(ctx context.Context, binary, dir, origin, node string, accepted bool) error {
	ctx, cancel := context.WithTimeout(ctx, reportTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, binary, "--lab-dir", dir, "--origin", origin, "--node", node)
	var stdout, stderr outputCapture
	cmd.Env, cmd.Stdout, cmd.Stderr, cmd.WaitDelay = childEnv(), &stdout, &stderr, childWaitDelay
	err := cmd.Run()
	if ctx.Err() != nil {
		return errors.New("fleet-report deadline or cancellation")
	}
	out, bigOut := stdout.snapshot()
	diagnostic, bigErr := stderr.snapshot()
	if accepted {
		if err != nil || bigOut || bigErr || out != "ACCEPTED\n" || diagnostic != "" {
			return errors.New("fleet-report did not exit zero with exactly the ACCEPTED line")
		}
		return nil
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 1 || bigOut || bigErr || out != "" || strings.TrimSpace(diagnostic) == "" {
		return errors.New("fleet-report did not exit one with empty stdout and a diagnostic")
	}
	return nil
}
