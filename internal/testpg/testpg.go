// Package testpg supplies native PostgreSQL databases for tests: a clone of a migrated template on
// a server the test binary shares (Migrated), or a private server for the tests that need one (Start).
// Missing binaries or startup failure are fatal, never a skip and never a Docker fallback.
package testpg

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Superuser is the cluster's bootstrap superuser, the role Start's URL connects as.
const Superuser = "finstore_super"

// Database is the database Start creates for the test. A clone from Migrated has another name: see
// DatabaseName.
const Database = "finstore"

// Timeouts. A start waits for the server to accept connections for startTimeoutSeconds, which a
// loaded machine running every package's tests in parallel can need well over 15 s for; commandTimeout
// bounds each helper command and must outlast the longest wait it makes, so the command is never
// killed while pg_ctl is still waiting.
const (
	startTimeoutSeconds = 60
	stopTimeoutSeconds  = 30
	commandTimeout      = 2 * time.Minute
)

// Start starts a private server with one empty database, Database, and returns a pgx URL for
// Superuser on it, over a Unix socket with TCP disabled. Authentication is trust, so any role in the
// cluster can connect without a password: use UserURL to connect as another role. The server is
// stopped and removed when the test ends.
//
// Roles, and settings made on them, belong to a server and not to a database, so a test that changes
// one, restores a dump or needs a server nothing has been set up on uses Start. Every other test
// uses Migrated, which is far cheaper. A test that calls Start must be listed in privateServers
// with its reason; one that is not fails here.
func Start(t testing.TB) string {
	t.Helper()
	if err := checkPrivate(testPackage, t.Name()); err != nil {
		t.Fatal(err)
	}
	srv, err := startServer("")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := srv.stop(); err != nil {
			t.Error(err)
		}
	})
	if err := srv.admin(context.Background(), "CREATE DATABASE "+Database); err != nil {
		t.Fatalf("create native fixture database: %v", err)
	}
	return srv.url(Database)
}

// server is a running PostgreSQL server whose files, socket included, are all under root.
type server struct {
	root string
	bins map[string]string
}

// startServer initialises and starts a server. extraConf is added to its postgresql.conf.
func startServer(extraConf string) (_ *server, err error) {
	srv := &server{bins: make(map[string]string)}
	for _, name := range []string{"initdb", "pg_ctl", "postgres"} {
		path, err := exec.LookPath(name)
		if err != nil {
			return nil, fmt.Errorf("native PostgreSQL prerequisite: %s: %w", name, err)
		}
		srv.bins[name] = path
	}
	// Keep the Unix socket pathname below the macOS 104-byte limit even when
	// Go's per-test temporary directory name is long.
	if srv.root, err = os.MkdirTemp("", "finstore-pg-"); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			_ = os.RemoveAll(srv.root)
		}
	}()
	if out, err := srv.execute("initdb", "-D", srv.data(), "-A", "trust", "-U", Superuser, "--no-locale", "--encoding=UTF8"); err != nil {
		return nil, fmt.Errorf("initdb: %w\n%s", err, out)
	}
	// Configuration is a file, not shell quoting of a potentially unusual path.
	conf := "listen_addresses = ''\nunix_socket_permissions = 0700\nunix_socket_directories = '" +
		strings.ReplaceAll(srv.root, "'", "''") + "'\nfsync = off\nfull_page_writes = off\nsynchronous_commit = off\n" + extraConf
	if err := os.WriteFile(filepath.Join(srv.data(), "postgresql.conf"), []byte(conf), 0o600); err != nil {
		return nil, err
	}
	logFile := filepath.Join(srv.root, "server.log")
	if out, err := srv.execute("pg_ctl", "-D", srv.data(), "-l", logFile, "-w", "-t", strconv.Itoa(startTimeoutSeconds), "start"); err != nil {
		log, _ := os.ReadFile(logFile) // #nosec G304 -- our own temporary directory
		_ = srv.stop()                 // it may have started after the wait ended
		return nil, fmt.Errorf("start native PostgreSQL: %w\n%s\n%s", err, out, log)
	}
	return srv, nil
}

func (s *server) data() string { return filepath.Join(s.root, "data") }

// url is a pgx URL for Superuser on database.
func (s *server) url(database string) string {
	return fmt.Sprintf("postgresql://%s@/%s?host=%s&sslmode=disable", Superuser, database, url.QueryEscape(s.root))
}

// stop stops the server and removes its files.
func (s *server) stop() error {
	defer func() { _ = os.RemoveAll(s.root) }()
	if out, err := s.execute("pg_ctl", "-D", s.data(), "-m", "immediate", "-w", "-t", strconv.Itoa(stopTimeoutSeconds), "stop"); err != nil {
		return fmt.Errorf("stop native PostgreSQL: %w\n%s", err, out)
	}
	return nil
}

func (s *server) execute(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), commandTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.bins[name], args...) // #nosec G204 -- binaries found on PATH, fixed arguments
	// Do not let a developer's PG environment redirect utility connections.
	for _, value := range os.Environ() {
		if !strings.HasPrefix(value, "PG") {
			cmd.Env = append(cmd.Env, value)
		}
	}
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// admin runs statements as Superuser on the server's own postgres database, each on its own: CREATE
// DATABASE and DROP DATABASE refuse to run in a transaction.
func (s *server) admin(ctx context.Context, statements ...string) error {
	ctx, cancel := context.WithTimeout(ctx, commandTimeout)
	defer cancel()
	conn, err := pgx.Connect(ctx, s.url("postgres"))
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	for _, stmt := range statements {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("%s: %w", stmt, err)
		}
	}
	return nil
}

// UserURL returns rawURL with its user replaced by user, for connecting to the same cluster and
// database as another role.
func UserURL(t testing.TB, rawURL, user string) string {
	t.Helper()
	out, err := userURL(rawURL, user)
	if err != nil {
		t.Fatalf("parse test database URL: %v", err)
	}
	return out
}

func userURL(rawURL, user string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	u.User = url.User(user)
	return u.String(), nil
}

// DatabaseURL returns rawURL with its database replaced by database.
func DatabaseURL(t testing.TB, rawURL, database string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse test database URL: %v", err)
	}
	u.Path = "/" + database
	return u.String()
}

// DatabaseName returns the name of the database rawURL connects to.
func DatabaseName(t testing.TB, rawURL string) string {
	t.Helper()
	u, err := url.Parse(rawURL)
	if err != nil {
		t.Fatalf("parse test database URL: %v", err)
	}
	return strings.TrimPrefix(u.Path, "/")
}
