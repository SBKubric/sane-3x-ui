package main

import (
	"context"
	"net"
	"testing"
	"time"
)

// Model the driver's post-handshake clearing of the socket deadline. Even a
// read that has no driver-level cancellation hook must return on shutdown.
func TestSocketLifetimeInterruptsBlockedIO(t *testing.T) {
	for _, tc := range []string{"read", "write", "stall"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			a, b := net.Pipe()
			defer b.Close()
			wait := 4 * time.Second
			if tc == "stall" {
				wait = 50 * time.Millisecond
			}
			c := guardSocket(ctx, a, wait)
			defer c.Close()
			if err := c.SetDeadline(time.Time{}); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				var err error
				if tc == "write" {
					_, err = c.Write([]byte("x"))
				} else {
					_, err = c.Read(make([]byte, 1))
				}
				done <- err
			}()
			if tc != "stall" {
				cancel()
			}
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("blocked IO succeeded")
				}
			case <-time.After(time.Second):
				t.Fatal("socket stayed blocked")
			}
		})
	}
}

func TestDBLifetimeDisarmsOnlyAfterSuccessfulStartup(t *testing.T) {
	for _, ok := range []bool{false, true} {
		startup, cancel := context.WithCancel(t.Context())
		lifetime, stop := context.WithCancel(t.Context())
		err := verifyStartup(startup, stop, func(ctx context.Context) error {
			if _, bounded := ctx.Deadline(); !bounded {
				t.Error("startup has no deadline")
			}
			if !ok {
				cancel()
				select {
				case <-lifetime.Done():
				case <-time.After(time.Second):
					t.Error("pool did not stop during verify")
				}
			}
			return nil
		})
		cancel()
		if ok && (err != nil || lifetime.Err() != nil) {
			t.Error("startup timer killed a healthy pool")
		}
		if !ok && err == nil {
			t.Error("canceled startup accepted")
		}
		stop()
	}
}
