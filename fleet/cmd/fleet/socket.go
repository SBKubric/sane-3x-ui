package main

import (
	"context"
	"errors"
	"net"
	"time"
)

// lib/pq clears its connect deadline after startup and only watches a
// transaction context once BEGIN returns. Interrupt the actual socket on
// cancellation, including during BEGIN. After a successful check, the pool
// must survive until the HTTP server finishes draining.
func verifyStartup(ctx context.Context, stopSockets context.CancelFunc, verify func(context.Context) error) error {
	startup, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	disarm := context.AfterFunc(startup, stopSockets)
	err := verify(startup)
	disarm()
	if err != nil {
		return err
	}
	return startup.Err()
}

type labDialer struct{ life context.Context }

func (d labDialer) Dial(network, address string) (net.Conn, error) {
	return d.DialTimeout(network, address, 2*time.Second)
}
func (d labDialer) DialTimeout(network, address string, timeout time.Duration) (net.Conn, error) {
	ctx, cancel := context.WithTimeout(d.life, timeout)
	defer cancel()
	return d.DialContext(ctx, network, address)
}
func (d labDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	if network != "unix" || address != "/var/run/postgresql/.s.PGSQL.5432" {
		return nil, errors.New("unexpected lab socket")
	}
	if err := d.life.Err(); err != nil {
		return nil, err
	}
	dial, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(d.life, cancel)
	defer stop()
	var nd net.Dialer
	raw, err := nd.DialContext(dial, network, address)
	if err != nil {
		return nil, err
	}
	return guardSocket(d.life, raw, 4*time.Second), nil
}

// Limit individual stalled operations as well as startup. Do not overwrite
// shorter handshake deadlines or expire an idle pooled connection.
type labSocket struct {
	net.Conn
	stop  func() bool
	stall time.Duration
}

func guardSocket(ctx context.Context, raw net.Conn, stall time.Duration) *labSocket {
	return &labSocket{Conn: raw, stop: context.AfterFunc(ctx, func() { _ = raw.Close() }), stall: stall}
}
func (s *labSocket) Close() error { s.stop(); return s.Conn.Close() }
func (s *labSocket) Read(p []byte) (int, error) {
	timer := time.AfterFunc(s.stall, func() { _ = s.Close() })
	defer timer.Stop()
	return s.Conn.Read(p)
}
func (s *labSocket) Write(p []byte) (int, error) {
	timer := time.AfterFunc(s.stall, func() { _ = s.Close() })
	defer timer.Stop()
	return s.Conn.Write(p)
}
