package main

import (
	"fmt"
	"io"
	"os"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 1 {
		switch args[0] {
		case "check-migrations":
			svc, err := control.New()
			if err != nil {
				fmt.Fprintln(stderr, err)
				return 1
			}
			plan := svc.MigrationPlan()
			for _, m := range plan {
				if _, err := fmt.Fprintf(stdout, "%04d %s %s\n", m.Version, m.Owner, m.Schema); err != nil {
					fmt.Fprintln(stderr, "could not write migration check result")
					return 1
				}
			}
			if _, err := fmt.Fprintf(stdout, "migration registrations validated offline: %d (SQL not executed)\n", len(plan)); err != nil {
				fmt.Fprintln(stderr, "could not write migration check result")
				return 1
			}
			return 0
		case "serve":
			fmt.Fprintln(stderr, "fleet serve is not implemented; no listener was started")
			return 1
		}
	}
	fmt.Fprintln(stderr, "usage: fleet check-migrations")
	return 2
}
