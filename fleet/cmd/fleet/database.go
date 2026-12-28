package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"runtime"
	"time"

	"github.com/lib/pq"
)

// Construct the connector from explicit fields. Parsing a DSN would allow
// ambient PG* options or a service file to redirect the lab process.
func connectionConfig() pq.Config {
	return pq.Config{
		Host: "/var/run/postgresql", Port: 5432,
		User: "fleet_neutral", Database: "fleet_neutral_lab",
		// The driver otherwise consults ~/.pgpass, even for local sockets. On
		// Linux /dev/null is not a directory, so no password file can be read.
		Passfile:       "/dev/null/pgpass-disabled",
		SSLMode:        pq.SSLModeDisable, // Unix domain socket only; no TCP alternative.
		ConnectTimeout: 2 * time.Second, ApplicationName: "fleet-neutral-lab",
		ClientEncoding: "UTF8", Datestyle: "ISO, MDY",
		Runtime: map[string]string{"search_path": "pg_catalog,pg_temp", "lock_timeout": "1s", "statement_timeout": "2s", "idle_in_transaction_session_timeout": "3s"},
	}
}

func labPool(lifetime context.Context) (*sql.DB, error) {
	// pq evaluates its protocol debug switch at package initialization, before
	// main can sanitize the environment. Refuse to start rather than trace data.
	if runtime.GOOS != "linux" || os.Getenv("PQGO_DEBUG") != "" {
		return nil, errors.New("unsupported lab environment")
	}
	connector, err := pq.NewConnectorConfig(connectionConfig())
	if err != nil {
		return nil, err
	}
	connector.Dialer(labDialer{life: lifetime})
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(2)
	db.SetConnMaxIdleTime(time.Minute)
	return db, nil
}
