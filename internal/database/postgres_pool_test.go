package database

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"
)

// unsetPoolEnv clears the pool variables so a test starts from the defaults whatever the
// environment of the developer or CI machine is.
func unsetPoolEnv(t *testing.T) {
	t.Helper()
	t.Setenv(EnvPostgresMaxOpenConns, "")
	t.Setenv(EnvPostgresMaxIdleConns, "")
	t.Setenv(EnvPostgresConnMaxLifetime, "")
}

func TestPostgresPoolConfigFromEnvDefaults(t *testing.T) {
	unsetPoolEnv(t)

	got, err := PostgresPoolConfigFromEnv()
	if err != nil {
		t.Fatalf("PostgresPoolConfigFromEnv() error = %v", err)
	}
	want := PostgresPoolConfig{MaxOpenConns: 25, MaxIdleConns: 5, ConnMaxLifetime: 30 * time.Minute}
	if got != want {
		t.Fatalf("defaults = %+v, want %+v (the previously hard-coded values)", got, want)
	}
	if got != DefaultPostgresPoolConfig() {
		t.Fatalf("PostgresPoolConfigFromEnv() = %+v, want DefaultPostgresPoolConfig() = %+v", got, DefaultPostgresPoolConfig())
	}
}

func TestPostgresPoolConfigFromEnv(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
		want PostgresPoolConfig
	}{
		{
			name: "all overridden",
			env: map[string]string{
				EnvPostgresMaxOpenConns:    "60",
				EnvPostgresMaxIdleConns:    "20",
				EnvPostgresConnMaxLifetime: "1h",
			},
			want: PostgresPoolConfig{MaxOpenConns: 60, MaxIdleConns: 20, ConnMaxLifetime: time.Hour},
		},
		{
			name: "only the open limit",
			env:  map[string]string{EnvPostgresMaxOpenConns: "100"},
			want: PostgresPoolConfig{MaxOpenConns: 100, MaxIdleConns: 5, ConnMaxLifetime: 30 * time.Minute},
		},
		{
			name: "only the lifetime, with a compound duration",
			env:  map[string]string{EnvPostgresConnMaxLifetime: "1h30m"},
			want: PostgresPoolConfig{MaxOpenConns: 25, MaxIdleConns: 5, ConnMaxLifetime: 90 * time.Minute},
		},
		{
			name: "surrounding spaces are ignored",
			env: map[string]string{
				EnvPostgresMaxOpenConns:    " 8 ",
				EnvPostgresMaxIdleConns:    " 2 ",
				EnvPostgresConnMaxLifetime: " 45s ",
			},
			want: PostgresPoolConfig{MaxOpenConns: 8, MaxIdleConns: 2, ConnMaxLifetime: 45 * time.Second},
		},
		{
			name: "open limit below the default idle limit lowers the unset idle limit",
			env:  map[string]string{EnvPostgresMaxOpenConns: "3"},
			want: PostgresPoolConfig{MaxOpenConns: 3, MaxIdleConns: 3, ConnMaxLifetime: 30 * time.Minute},
		},
		{
			name: "explicit idle limit above the open limit is reported as configured",
			env: map[string]string{
				EnvPostgresMaxOpenConns: "10",
				EnvPostgresMaxIdleConns: "50",
			},
			// Clamped (with a warning) when the pool is created, see TestPostgresPoolConfigResolve.
			want: PostgresPoolConfig{MaxOpenConns: 10, MaxIdleConns: 50, ConnMaxLifetime: 30 * time.Minute},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			unsetPoolEnv(t)
			for key, value := range tt.env {
				t.Setenv(key, value)
			}
			got, err := PostgresPoolConfigFromEnv()
			if err != nil {
				t.Fatalf("PostgresPoolConfigFromEnv() error = %v", err)
			}
			if got != tt.want {
				t.Fatalf("PostgresPoolConfigFromEnv() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestPostgresPoolConfigFromEnvRejectsInvalidValues(t *testing.T) {
	tests := []struct {
		name  string
		key   string
		value string
	}{
		{"open not a number", EnvPostgresMaxOpenConns, "many"},
		{"open zero", EnvPostgresMaxOpenConns, "0"},
		{"open negative", EnvPostgresMaxOpenConns, "-4"},
		{"open fractional", EnvPostgresMaxOpenConns, "2.5"},
		{"open overflow", EnvPostgresMaxOpenConns, "99999999999"},
		{"idle not a number", EnvPostgresMaxIdleConns, "few"},
		{"idle zero", EnvPostgresMaxIdleConns, "0"},
		{"idle negative", EnvPostgresMaxIdleConns, "-1"},
		{"lifetime not a duration", EnvPostgresConnMaxLifetime, "soon"},
		{"lifetime without unit", EnvPostgresConnMaxLifetime, "30"},
		{"lifetime zero", EnvPostgresConnMaxLifetime, "0s"},
		{"lifetime negative", EnvPostgresConnMaxLifetime, "-5m"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			unsetPoolEnv(t)
			t.Setenv(tt.key, tt.value)

			_, err := PostgresPoolConfigFromEnv()
			if err == nil {
				t.Fatalf("PostgresPoolConfigFromEnv() with %s=%q succeeded, want an error", tt.key, tt.value)
			}
			if !strings.Contains(err.Error(), tt.key) {
				t.Fatalf("error %q does not name the variable %s", err, tt.key)
			}
		})
	}
}

func TestPostgresPoolConfigResolve(t *testing.T) {
	t.Run("zero fields take the defaults without warnings", func(t *testing.T) {
		var logs bytes.Buffer
		got, err := PostgresPoolConfig{}.resolve(slog.New(slog.NewTextHandler(&logs, nil)))
		if err != nil {
			t.Fatalf("resolve() error = %v", err)
		}
		if got != DefaultPostgresPoolConfig() {
			t.Fatalf("resolve() = %+v, want %+v", got, DefaultPostgresPoolConfig())
		}
		if logs.Len() != 0 {
			t.Fatalf("resolve() logged %q, want nothing", logs.String())
		}
	})

	t.Run("idle above open is clamped with a warning", func(t *testing.T) {
		var logs bytes.Buffer
		got, err := PostgresPoolConfig{MaxOpenConns: 10, MaxIdleConns: 50, ConnMaxLifetime: time.Minute}.
			resolve(slog.New(slog.NewTextHandler(&logs, nil)))
		if err != nil {
			t.Fatalf("resolve() error = %v", err)
		}
		if got.MaxOpenConns != 10 || got.MaxIdleConns != 10 || got.ConnMaxLifetime != time.Minute {
			t.Fatalf("resolve() = %+v, want open=10 idle=10 lifetime=1m", got)
		}
		out := logs.String()
		if !strings.Contains(out, "level=WARN") || !strings.Contains(out, "max_idle_conns=50") || !strings.Contains(out, "max_open_conns=10") {
			t.Fatalf("expected a WARN naming both limits, got %q", out)
		}
	})

	t.Run("idle equal to open is accepted", func(t *testing.T) {
		var logs bytes.Buffer
		got, err := PostgresPoolConfig{MaxOpenConns: 7, MaxIdleConns: 7}.resolve(slog.New(slog.NewTextHandler(&logs, nil)))
		if err != nil || got.MaxIdleConns != 7 || logs.Len() != 0 {
			t.Fatalf("resolve() = %+v, %v, logs=%q; want idle=7, no error, no logs", got, err, logs.String())
		}
	})

	t.Run("a nil logger is tolerated", func(t *testing.T) {
		got, err := PostgresPoolConfig{MaxOpenConns: 2, MaxIdleConns: 9}.resolve(nil)
		if err != nil || got.MaxIdleConns != 2 {
			t.Fatalf("resolve() = %+v, %v; want idle clamped to 2", got, err)
		}
	})

	t.Run("negative values are rejected", func(t *testing.T) {
		for _, cfg := range []PostgresPoolConfig{
			{MaxOpenConns: -1},
			{MaxIdleConns: -1},
			{ConnMaxLifetime: -time.Second},
		} {
			if _, err := cfg.resolve(nil); err == nil {
				t.Fatalf("resolve(%+v) succeeded, want an error", cfg)
			}
		}
	})
}

func TestConnectPostgresFromEnvFailsFastOnInvalidPool(t *testing.T) {
	t.Setenv("POSTGRES_DSN", "postgres://nobody@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	t.Setenv("DATABASE_URL", "")
	t.Setenv("ENABLE_AUTO_MIGRATE", "")
	unsetPoolEnv(t)
	t.Setenv(EnvPostgresMaxOpenConns, "0")

	start := time.Now()
	connection, err := ConnectPostgresFromEnv(slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)))
	if err == nil {
		_ = connection.Close()
		t.Fatal("ConnectPostgresFromEnv() succeeded with POSTGRES_MAX_OPEN_CONNS=0, want an error")
	}
	if !strings.Contains(err.Error(), EnvPostgresMaxOpenConns) {
		t.Fatalf("error %q does not name %s", err, EnvPostgresMaxOpenConns)
	}
	if strings.Contains(err.Error(), "open postgres connection") || strings.Contains(err.Error(), "ping postgres") {
		t.Fatalf("pool settings must be rejected before connecting, got %q", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("rejecting the pool settings took %s, it must not try to connect", elapsed)
	}
}

func TestConnectPostgresFromEnvIgnoresPoolSettingsWithoutDSN(t *testing.T) {
	for _, key := range []string{"POSTGRES_DSN", "DATABASE_URL", "POSTGRES_HOST"} {
		t.Setenv(key, "")
	}
	unsetPoolEnv(t)
	t.Setenv(EnvPostgresMaxOpenConns, "not-a-number")

	connection, err := ConnectPostgresFromEnv(nil)
	if connection != nil || err != nil {
		t.Fatalf("ConnectPostgresFromEnv() = (%v, %v), want (nil, nil) when postgres is not configured", connection, err)
	}
}

func TestPostgresDSNPrecedenceIsUnchanged(t *testing.T) {
	t.Setenv("POSTGRES_HOST", "split-host")
	t.Setenv("DATABASE_URL", "postgres://u:p@database-url-host:5432/db")
	t.Setenv("POSTGRES_DSN", "postgres://u:p@postgres-dsn-host:5432/db")
	if got := PostgresDSNFromEnv(); !strings.Contains(got, "postgres-dsn-host") {
		t.Fatalf("PostgresDSNFromEnv() = %q, want POSTGRES_DSN to win", got)
	}

	t.Setenv("POSTGRES_DSN", "")
	if got := PostgresDSNFromEnv(); !strings.Contains(got, "database-url-host") {
		t.Fatalf("PostgresDSNFromEnv() = %q, want DATABASE_URL when POSTGRES_DSN is empty", got)
	}

	t.Setenv("DATABASE_URL", "")
	if got := PostgresDSNFromEnv(); !strings.Contains(got, "split-host") {
		t.Fatalf("PostgresDSNFromEnv() = %q, want the split variables when no DSN is set", got)
	}
}

func TestValidatePostgresConfigRejectsNegativePool(t *testing.T) {
	if err := validatePostgresConfig(PostgresConfig{Pool: PostgresPoolConfig{MaxOpenConns: -1}}); err == nil {
		t.Fatal("expected a negative pool size to be rejected")
	}
	if err := validatePostgresConfig(PostgresConfig{}); err != nil {
		t.Fatalf("the zero pool config means defaults and must be valid: %v", err)
	}
}

// TestConnectPostgresFromEnvAppliesPoolSettings opens a real connection and checks that the
// configured pool settings reach database/sql and that the effective values are logged once.
func TestConnectPostgresFromEnvAppliesPoolSettings(t *testing.T) {
	testcontainers.SkipIfProviderIsNotHealthy(t)

	ctx := context.Background()
	container, err := testcontainers.GenericContainer(ctx, testcontainers.GenericContainerRequest{
		ContainerRequest: testcontainers.ContainerRequest{
			Image:        "postgres:16-alpine",
			ExposedPorts: []string{"5432/tcp"},
			Env: map[string]string{
				"POSTGRES_DB":       "observer",
				"POSTGRES_USER":     "observer",
				"POSTGRES_PASSWORD": "password",
			},
			WaitingFor: wait.ForLog("database system is ready to accept connections").WithOccurrence(2),
		},
		Started: true,
	})
	if err != nil {
		t.Fatalf("start postgres container: %v", err)
	}
	defer func() { _ = container.Terminate(ctx) }()

	host, err := container.Host(ctx)
	if err != nil {
		t.Fatalf("postgres container host: %v", err)
	}
	port, err := container.MappedPort(ctx, "5432")
	if err != nil {
		t.Fatalf("postgres container mapped port: %v", err)
	}

	t.Setenv("POSTGRES_DSN", fmt.Sprintf("postgres://observer:password@%s:%s/observer?sslmode=disable", host, port.Port()))
	t.Setenv("DATABASE_URL", "")
	t.Setenv("ENABLE_AUTO_MIGRATE", "")

	t.Run("configured values", func(t *testing.T) {
		unsetPoolEnv(t)
		t.Setenv(EnvPostgresMaxOpenConns, "12")
		t.Setenv(EnvPostgresMaxIdleConns, "4")
		t.Setenv(EnvPostgresConnMaxLifetime, "7m")

		var logs bytes.Buffer
		connection, err := ConnectPostgresFromEnv(slog.New(slog.NewTextHandler(&logs, nil)))
		if err != nil {
			t.Fatalf("ConnectPostgresFromEnv() error = %v", err)
		}
		registerDatabaseTestCleanup(t, "close PostgreSQL connection", connection.Close)

		sqlDB, err := connection.DB.DB()
		if err != nil {
			t.Fatalf("sql.DB: %v", err)
		}
		if got := sqlDB.Stats().MaxOpenConnections; got != 12 {
			t.Fatalf("MaxOpenConnections = %d, want 12", got)
		}
		out := logs.String()
		if n := strings.Count(out, "connected to postgres"); n != 1 {
			t.Fatalf("expected the effective pool settings to be logged once, got %d lines: %q", n, out)
		}
		for _, want := range []string{"level=INFO", "max_open_conns=12", "max_idle_conns=4", "conn_max_lifetime=7m0s"} {
			if !strings.Contains(out, want) {
				t.Fatalf("log %q does not contain %q", out, want)
			}
		}
	})

	t.Run("defaults", func(t *testing.T) {
		unsetPoolEnv(t)

		var logs bytes.Buffer
		connection, err := ConnectPostgresFromEnv(slog.New(slog.NewTextHandler(&logs, nil)))
		if err != nil {
			t.Fatalf("ConnectPostgresFromEnv() error = %v", err)
		}
		registerDatabaseTestCleanup(t, "close PostgreSQL connection", connection.Close)

		sqlDB, err := connection.DB.DB()
		if err != nil {
			t.Fatalf("sql.DB: %v", err)
		}
		if got := sqlDB.Stats().MaxOpenConnections; got != 25 {
			t.Fatalf("MaxOpenConnections = %d, want the default 25", got)
		}
		out := logs.String()
		for _, want := range []string{"max_open_conns=25", "max_idle_conns=5", "conn_max_lifetime=30m0s"} {
			if !strings.Contains(out, want) {
				t.Fatalf("log %q does not contain %q", out, want)
			}
		}
	})

	t.Run("explicit idle above open is clamped with a warning", func(t *testing.T) {
		unsetPoolEnv(t)
		t.Setenv(EnvPostgresMaxOpenConns, "6")
		t.Setenv(EnvPostgresMaxIdleConns, "30")

		var logs bytes.Buffer
		connection, err := ConnectPostgresFromEnv(slog.New(slog.NewTextHandler(&logs, nil)))
		if err != nil {
			t.Fatalf("ConnectPostgresFromEnv() error = %v", err)
		}
		registerDatabaseTestCleanup(t, "close PostgreSQL connection", connection.Close)

		out := logs.String()
		if !strings.Contains(out, "level=WARN") {
			t.Fatalf("expected a WARN for the contradictory idle limit, got %q", out)
		}
		if !strings.Contains(out, "max_idle_conns=6") {
			t.Fatalf("expected the effective idle limit 6 in the Info line, got %q", out)
		}
	})
}
