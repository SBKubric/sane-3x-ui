package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/SBKubric/sane-3x-ui/fleet/internal/control"
	"github.com/SBKubric/sane-3x-ui/fleet/migrations"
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
		case "print-lab-bootstrap":
			script, err := migrations.RegisteredBootstrapSQL()
			if err != nil {
				fmt.Fprintln(stderr, "could not render lab migrations")
				return 1
			}
			if n, err := io.WriteString(stdout, script); err != nil || n != len(script) {
				fmt.Fprintln(stderr, "could not write lab migrations")
				return 1
			}
			return 0
		}
	}
	if len(args) == 3 && args[0] == "serve" && args[1] == "--lab-dir" && filepath.IsAbs(args[2]) && filepath.Clean(args[2]) == args[2] {
		if err := serveLab(args[2], stdout); err != nil {
			// Never print wrapped filesystem, TLS, driver or SQL errors.
			fmt.Fprintln(stderr, "fleet: local neutral service failed")
			return 1
		}
		return 0
	}
	fmt.Fprintln(stderr, "usage: fleet check-migrations | print-lab-bootstrap | serve --lab-dir /absolute/directory")
	return 2
}
