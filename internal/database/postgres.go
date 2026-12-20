package database

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	gormlogger "gorm.io/gorm/logger"

	"github.com/stanterprise/observer/internal/models"
)

const (
	// EnvPostgresMaxOpenConns, EnvPostgresMaxIdleConns and EnvPostgresConnMaxLifetime configure
	// the database/sql connection pool read by ConnectPostgresFromEnv.
	EnvPostgresMaxOpenConns    = "POSTGRES_MAX_OPEN_CONNS"
	EnvPostgresMaxIdleConns    = "POSTGRES_MAX_IDLE_CONNS"
	EnvPostgresConnMaxLifetime = "POSTGRES_CONN_MAX_LIFETIME"

	// DefaultPostgresMaxOpenConns, DefaultPostgresMaxIdleConns and DefaultPostgresConnMaxLifetime
	// are the pool settings used when nothing is configured (the values that used to be hard-coded).
	DefaultPostgresMaxOpenConns    = 25
	DefaultPostgresMaxIdleConns    = 5
	DefaultPostgresConnMaxLifetime = 30 * time.Minute
)

// PostgresPoolConfig holds the database/sql connection pool settings. In a PostgresConfig (and in
// ConnectPostgresWithPool) a zero field means "use the default".
type PostgresPoolConfig struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
}

// DefaultPostgresPoolConfig returns the pool settings used when nothing is configured (25/5/30m).
func DefaultPostgresPoolConfig() PostgresPoolConfig {
	return PostgresPoolConfig{
		MaxOpenConns:    DefaultPostgresMaxOpenConns,
		MaxIdleConns:    DefaultPostgresMaxIdleConns,
		ConnMaxLifetime: DefaultPostgresConnMaxLifetime,
	}
}

// validate rejects negative settings; zero fields are legal here because they mean "default".
func (c PostgresPoolConfig) validate() error {
	if c.MaxOpenConns < 0 {
		return fmt.Errorf("postgres max open conns (%s) must be positive, got %d", EnvPostgresMaxOpenConns, c.MaxOpenConns)
	}
	if c.MaxIdleConns < 0 {
		return fmt.Errorf("postgres max idle conns (%s) must be positive, got %d", EnvPostgresMaxIdleConns, c.MaxIdleConns)
	}
	if c.ConnMaxLifetime < 0 {
		return fmt.Errorf("postgres conn max lifetime (%s) must be positive, got %s", EnvPostgresConnMaxLifetime, c.ConnMaxLifetime)
	}
	return nil
}

// resolve returns the effective pool settings: zero fields take their defaults, and an idle limit
// above the open limit is lowered to the open limit (database/sql would do the same silently, here
// it is logged as a warning because it means the configuration is contradictory).
func (c PostgresPoolConfig) resolve(logger *slog.Logger) (PostgresPoolConfig, error) {
	if err := c.validate(); err != nil {
		return PostgresPoolConfig{}, err
	}
	defaults := DefaultPostgresPoolConfig()
	if c.MaxOpenConns == 0 {
		c.MaxOpenConns = defaults.MaxOpenConns
	}
	if c.MaxIdleConns == 0 {
		c.MaxIdleConns = defaults.MaxIdleConns
	}
	if c.ConnMaxLifetime == 0 {
		c.ConnMaxLifetime = defaults.ConnMaxLifetime
	}
	if c.MaxIdleConns > c.MaxOpenConns {
		if logger != nil {
			logger.Warn("postgres max idle conns exceeds max open conns; lowering it",
				"max_idle_conns", c.MaxIdleConns, "max_open_conns", c.MaxOpenConns)
		}
		c.MaxIdleConns = c.MaxOpenConns
	}
	return c, nil
}

// PostgresPoolConfigFromEnv reads POSTGRES_MAX_OPEN_CONNS, POSTGRES_MAX_IDLE_CONNS and
// POSTGRES_CONN_MAX_LIFETIME (a Go duration such as "30m"). Unset variables keep their defaults
// (25, 5 and 30m). Unparsable or non-positive values are errors, so a bad setting fails the
// service at startup instead of silently degrading it. When only the open limit is configured and
// it is below the default idle limit, the idle limit follows it; an idle limit that is set
// explicitly above the open limit is lowered with a warning when the pool is created.
func PostgresPoolConfigFromEnv() (PostgresPoolConfig, error) {
	return PostgresPoolConfigFromEnvWithDefaults(DefaultPostgresPoolConfig())
}

// PostgresPoolConfigFromEnvWithDefaults applies environment overrides to the caller's pool defaults.
func PostgresPoolConfigFromEnvWithDefaults(cfg PostgresPoolConfig) (PostgresPoolConfig, error) {
	maxOpen, openSet, err := parsePositiveIntEnv(EnvPostgresMaxOpenConns)
	if err != nil {
		return PostgresPoolConfig{}, err
	}
	if openSet {
		cfg.MaxOpenConns = maxOpen
	}

	maxIdle, idleSet, err := parsePositiveIntEnv(EnvPostgresMaxIdleConns)
	if err != nil {
		return PostgresPoolConfig{}, err
	}
	if idleSet {
		cfg.MaxIdleConns = maxIdle
	} else if cfg.MaxIdleConns > cfg.MaxOpenConns {
		cfg.MaxIdleConns = cfg.MaxOpenConns
	}

	lifetime, lifetimeSet, err := parsePositiveDurationEnv(EnvPostgresConnMaxLifetime)
	if err != nil {
		return PostgresPoolConfig{}, err
	}
	if lifetimeSet {
		cfg.ConnMaxLifetime = lifetime
	}

	return cfg, nil
}

func parsePositiveIntEnv(name string) (value int, set bool, err error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, false, nil
	}
	parsed, err := strconv.ParseInt(raw, 10, 32)
	if err != nil || parsed <= 0 {
		return 0, false, fmt.Errorf("invalid %s %q: must be a positive integer", name, raw)
	}
	return int(parsed), true, nil
}

func parsePositiveDurationEnv(name string) (value time.Duration, set bool, err error) {
	raw := strings.TrimSpace(os.Getenv(name))
	if raw == "" {
		return 0, false, nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil || parsed <= 0 {
		return 0, false, fmt.Errorf("invalid %s %q: must be a positive duration such as 30m", name, raw)
	}
	return parsed, true, nil
}

// PostgresConnection wraps a GORM DB connection to PostgreSQL.
type PostgresConnection struct {
	DB     *gorm.DB
	logger *slog.Logger
}

type PostgresConfig struct {
	DSN               string
	Env               string
	EnableAutoMigrate bool
	// Pool holds the connection pool settings; zero fields use the defaults (25/5/30m).
	Pool PostgresPoolConfig
}

// ConnectPostgres opens a GORM connection to PostgreSQL using the provided DSN
// and verifies the connection. It uses the default pool settings (25/5/30m).
func ConnectPostgres(dsn string, logger *slog.Logger) (*PostgresConnection, error) {
	return ConnectPostgresWithPool(dsn, DefaultPostgresPoolConfig(), logger)
}

// ConnectPostgresWithPool opens a GORM connection to PostgreSQL with the given connection pool
// settings and verifies the connection. The effective pool settings are logged once at Info.
func ConnectPostgresWithPool(dsn string, pool PostgresPoolConfig, logger *slog.Logger) (*PostgresConnection, error) {
	if logger == nil {
		logger = slog.Default()
	}
	pool, err := pool.resolve(logger)
	if err != nil {
		return nil, err
	}

	gormCfg := &gorm.Config{
		Logger: gormlogger.New(log.New(os.Stdout, "\r\n", log.LstdFlags), gormlogger.Config{
			LogLevel:                  gormlogger.Warn,
			IgnoreRecordNotFoundError: true,
		}),
		NowFunc: func() time.Time {
			return time.Now().UTC()
		},
	}

	db, err := gorm.Open(postgres.Open(dsn), gormCfg)
	if err != nil {
		return nil, fmt.Errorf("open postgres connection: %w", err)
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, fmt.Errorf("get underlying sql.DB: %w", err)
	}
	configurePostgresPool(sqlDB, pool)

	// Verify connectivity.
	if err := sqlDB.Ping(); err != nil {
		if closeErr := sqlDB.Close(); closeErr != nil {
			logger.Warn("failed to close PostgreSQL pool", "error", closeErr)
		}
		return nil, fmt.Errorf("ping postgres: %w", err)
	}

	logPostgresPool(logger, "connected to postgres", pool)
	return &PostgresConnection{DB: db, logger: logger}, nil
}

// OpenPostgresReadPool opens a lazy PostgreSQL pool for read-only workloads that
// probe connectivity separately. It never consults auto-migration settings.
func OpenPostgresReadPool(dsn string, pool PostgresPoolConfig, logger *slog.Logger) (*PostgresConnection, error) {
	return openLazyPostgresPool(dsn, pool, true, logger)
}

// OpenPostgresWritePool opens a lazy, writable PostgreSQL pool for a narrowly scoped writer (the
// Query metric result cache). Like OpenPostgresReadPool it never runs migrations; the privileges
// of the connecting role are the only bound on what it may write.
func OpenPostgresWritePool(dsn string, pool PostgresPoolConfig, logger *slog.Logger) (*PostgresConnection, error) {
	return openLazyPostgresPool(dsn, pool, false, logger)
}

func openLazyPostgresPool(dsn string, pool PostgresPoolConfig, readOnly bool, logger *slog.Logger) (*PostgresConnection, error) {
	if logger == nil {
		logger = slog.Default()
	}
	pool, err := pool.resolve(logger)
	if err != nil {
		return nil, err
	}
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		// The driver may include the input DSN in parse errors.
		return nil, errors.New("invalid PostgreSQL connection configuration")
	}
	if readOnly {
		cfg.RuntimeParams["default_transaction_read_only"] = "on"
	}
	sqlDB := stdlib.OpenDB(*cfg)
	configurePostgresPool(sqlDB, pool)
	db, err := gorm.Open(postgres.New(postgres.Config{Conn: sqlDB}), &gorm.Config{
		DisableAutomaticPing: true,
		Logger:               gormlogger.Default.LogMode(gormlogger.Silent),
	})
	if err != nil {
		if closeErr := sqlDB.Close(); closeErr != nil {
			logger.Warn("failed to close postgres pool", "error", closeErr)
		}
		return nil, fmt.Errorf("initialize postgres pool: %w", err)
	}
	message := "configured PostgreSQL write pool"
	if readOnly {
		message = "configured PostgreSQL read pool"
	}
	logPostgresPool(logger, message, pool)
	return &PostgresConnection{DB: db, logger: logger}, nil
}

func configurePostgresPool(db *sql.DB, pool PostgresPoolConfig) {
	db.SetMaxOpenConns(pool.MaxOpenConns)
	db.SetMaxIdleConns(pool.MaxIdleConns)
	db.SetConnMaxLifetime(pool.ConnMaxLifetime)
}

func logPostgresPool(logger *slog.Logger, message string, pool PostgresPoolConfig) {
	logger.Info(message,
		"max_open_conns", pool.MaxOpenConns,
		"max_idle_conns", pool.MaxIdleConns,
		"conn_max_lifetime", pool.ConnMaxLifetime.String())
}

func ConnectPostgresWithConfig(cfg PostgresConfig, logger *slog.Logger) (*PostgresConnection, error) {
	if err := validatePostgresConfig(cfg); err != nil {
		return nil, err
	}

	connection, err := ConnectPostgresWithPool(cfg.DSN, cfg.Pool, logger)
	if err != nil {
		return nil, err
	}

	if cfg.EnableAutoMigrate {
		if err := connection.DB.AutoMigrate(models.ModelsForMigration()...); err != nil {
			_ = connection.Close()
			return nil, fmt.Errorf("postgres auto-migrate: %w", err)
		}
	}

	return connection, nil
}

// PostgresDSNFromEnv reads a configured DSN or builds one from split environment
// variables, escaping credentials so reserved characters remain valid.
func PostgresDSNFromEnv() string {
	dsn := os.Getenv("POSTGRES_DSN")
	if dsn == "" {
		dsn = os.Getenv("DATABASE_URL")
	}
	if dsn != "" {
		return dsn
	}

	host := os.Getenv("POSTGRES_HOST")
	if host == "" {
		return ""
	}

	dsnURL := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(envOr("POSTGRES_USER", "observer"), os.Getenv("POSTGRES_PASSWORD")),
		Host:   net.JoinHostPort(host, envOr("POSTGRES_PORT", "5432")),
		Path:   "/" + envOr("POSTGRES_DB", "observer"),
		RawQuery: url.Values{
			"sslmode": []string{envOr("POSTGRES_SSLMODE", "disable")},
		}.Encode(),
	}
	return dsnURL.String()
}

// ConnectPostgresFromEnv reads PostgreSQL connection settings from the
// environment and opens a connection. Returns (nil, nil) if none are set so
// callers can treat Postgres as optional.
func ConnectPostgresFromEnv(logger *slog.Logger) (*PostgresConnection, error) {
	dsn := PostgresDSNFromEnv()
	if dsn == "" {
		return nil, nil
	}

	enableAutoMigrate, err := boolEnv("ENABLE_AUTO_MIGRATE")
	if err != nil {
		return nil, err
	}

	pool, err := PostgresPoolConfigFromEnv()
	if err != nil {
		return nil, err
	}

	return ConnectPostgresWithConfig(PostgresConfig{
		DSN:               dsn,
		Env:               envOr("ENV", envOr("APP_ENV", "")),
		EnableAutoMigrate: enableAutoMigrate,
		Pool:              pool,
	}, logger)
}

// Close releases the underlying database connection pool.
func (p *PostgresConnection) Close() error {
	if p == nil || p.DB == nil {
		return nil
	}
	sqlDB, err := p.DB.DB()
	if err != nil {
		return fmt.Errorf("get underlying sql.DB for close: %w", err)
	}
	return sqlDB.Close()
}

func validatePostgresConfig(cfg PostgresConfig) error {
	if cfg.EnableAutoMigrate && cfg.Env != "local" {
		return fmt.Errorf("AutoMigrate must not be enabled outside local development; set ENV=local or unset ENABLE_AUTO_MIGRATE")
	}
	return cfg.Pool.validate()
}

func boolEnv(key string) (bool, error) {
	value := os.Getenv(key)
	if value == "" {
		return false, nil
	}

	parsed, err := strconv.ParseBool(value)
	if err != nil {
		return false, fmt.Errorf("%s must be a valid boolean: %w", key, err)
	}

	return parsed, nil
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
