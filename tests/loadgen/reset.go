package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/nats-io/nats.go/jetstream"
	"go.mongodb.org/mongo-driver/mongo"
	"go.mongodb.org/mongo-driver/mongo/options"
	"go.mongodb.org/mongo-driver/x/mongo/driver/connstring"
)

// isLoopbackHost reports whether host is the local machine.
func isLoopbackHost(host string) bool {
	host = strings.Trim(host, "[]")
	if host == "" || strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// natsHosts extracts the hosts of a (comma separated) NATS URL list.
func natsHosts(raw string) []string {
	var hosts []string
	for _, part := range splitList(raw) {
		if !strings.Contains(part, "://") {
			part = "nats://" + part
		}
		if u, err := url.Parse(part); err == nil {
			hosts = append(hosts, u.Hostname())
		}
	}
	return hosts
}

func runReset(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("reset", flag.ContinueOnError)
	nf := addNATSFlags(fs, "nats://localhost:4222")
	dsn := fs.String("dsn", envOr("", "POSTGRES_DSN", "DATABASE_URL"), "PostgreSQL DSN (env POSTGRES_DSN)")
	mongoURI := fs.String("mongo-uri", envOr("", "MONGODB_URI", "MONGO_URI"), "MongoDB URI (env MONGODB_URI)")
	collections := fs.String("mongo-collections", "live_step_buffers,live_steps", "comma separated Mongo collections to drop")
	skipNATS := fs.Bool("skip-nats", false, "keep the JetStream stream")
	skipPG := fs.Bool("skip-pg", false, "keep the PostgreSQL data")
	skipMongo := fs.Bool("skip-mongo", false, "keep the Mongo collections")
	force := fs.Bool("force", false, "allow resetting servers that are not on this machine (loopback)")
	var usageErr error
	fs.Usage = func() {
		_, usageErr = fmt.Fprint(fs.Output(), `usage: loadgen reset [flags]

Returns the system to an empty state between runs: deletes the JetStream stream
(and with it every consumer), truncates every PostgreSQL table of the current
schema except schema_migrations (the schema and the migration state stay), and
drops the Mongo live step collections. Refuses to touch a server that is not on
this machine unless --force is given.

flags:
`)
		fs.PrintDefaults()
	}
	if err := parseFlags(fs, args); err != nil {
		return errors.Join(err, usageErr)
	}
	if usageErr != nil {
		return fmt.Errorf("print reset usage: %w", usageErr)
	}
	if (!*skipNATS && nf.url == "") || (!*skipPG && *dsn == "") || (!*skipMongo && *mongoURI == "") {
		return usagef("NATS url, --dsn and --mongo-uri are required unless the matching --skip-* is given")
	}

	if !*force {
		if !*skipNATS {
			for _, h := range natsHosts(nf.url) {
				if !isLoopbackHost(h) {
					return usagef("refusing to reset NATS at non-local host %q (use --force)", h)
				}
			}
		}
		if !*skipPG {
			cfg, err := pgx.ParseConfig(*dsn)
			if err != nil {
				return usagef("--dsn: %v", err)
			}
			if !strings.HasPrefix(cfg.Host, "/") && !isLoopbackHost(cfg.Host) {
				return usagef("refusing to reset PostgreSQL at non-local host %q (use --force)", cfg.Host)
			}
		}
		if !*skipMongo {
			cs, err := connstring.Parse(*mongoURI)
			if err != nil {
				return usagef("--mongo-uri: %v", err)
			}
			for _, h := range cs.Hosts {
				host, _, err := net.SplitHostPort(h)
				if err != nil {
					host = h
				}
				if !isLoopbackHost(host) {
					return usagef("refusing to reset MongoDB at non-local host %q (use --force)", host)
				}
			}
		}
	}

	if !*skipNATS {
		if err := resetNATS(ctx, nf); err != nil {
			return fmt.Errorf("reset nats: %w", err)
		}
	}
	if !*skipPG {
		if err := resetPG(ctx, *dsn); err != nil {
			return fmt.Errorf("reset postgres: %w", err)
		}
	}
	if !*skipMongo {
		if err := resetMongo(ctx, *mongoURI, splitList(*collections)); err != nil {
			return fmt.Errorf("reset mongodb: %w", err)
		}
	}
	return nil
}

func resetNATS(ctx context.Context, nf *natsFlags) error {
	nc, js, err := nf.connect()
	if err != nil {
		return err
	}
	defer nc.Close()
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := js.DeleteStream(cctx, nf.stream); err != nil {
		if errors.Is(err, jetstream.ErrStreamNotFound) {
			fmt.Fprintf(os.Stderr, "reset: stream %q does not exist\n", nf.stream)
			return nil
		}
		return err
	}
	fmt.Fprintf(os.Stderr, "reset: deleted stream %q and its consumers\n", nf.stream)
	return nil
}

func resetPG(ctx context.Context, dsn string) error {
	conn, err := pgx.Connect(ctx, dsn)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.Background()) }()
	rows, err := conn.Query(ctx,
		`SELECT quote_ident(tablename) FROM pg_tables
		 WHERE schemaname = current_schema() AND tablename <> 'schema_migrations' ORDER BY tablename`)
	if err != nil {
		return err
	}
	var tables []string
	for rows.Next() {
		var t string
		if err := rows.Scan(&t); err != nil {
			rows.Close()
			return err
		}
		tables = append(tables, t)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if len(tables) == 0 {
		fmt.Fprintln(os.Stderr, "reset: postgres has no tables to truncate (not migrated yet?)")
		return nil
	}
	if _, err := conn.Exec(ctx, "TRUNCATE TABLE "+strings.Join(tables, ", ")+" RESTART IDENTITY CASCADE"); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "reset: truncated %d postgres tables\n", len(tables))
	return nil
}

func resetMongo(ctx context.Context, uri string, collections []string) error {
	cs, err := connstring.Parse(uri)
	if err != nil {
		return err
	}
	dbName := cs.Database
	if dbName == "" {
		dbName = "observer"
	}
	cctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	client, err := mongo.Connect(cctx, options.Client().ApplyURI(uri).SetServerSelectionTimeout(10*time.Second))
	if err != nil {
		return err
	}
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer dcancel()
		_ = client.Disconnect(dctx)
	}()
	db := client.Database(dbName)
	for _, name := range collections {
		// Dropping a collection that does not exist is not an error.
		if err := db.Collection(name).Drop(cctx); err != nil {
			return fmt.Errorf("drop %s.%s: %w", dbName, name, err)
		}
	}
	fmt.Fprintf(os.Stderr, "reset: dropped mongo collections %s in database %q\n", strings.Join(collections, ", "), dbName)
	return nil
}
