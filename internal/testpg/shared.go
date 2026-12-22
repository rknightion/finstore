package testpg

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"

	"github.com/rknightion/finstore/internal/store"
)

// shared is the one server of this test binary, started by the first Migrated and stopped by Main.
var shared sharedServer

type sharedServer struct {
	mu        sync.Mutex
	inMain    bool // Main is running the tests, so the server will be stopped
	started   bool
	srv       *server
	err       error          // why it did not start
	templates map[int]string // template database by normaliser revision
	clones    int
}

// sharedConf holds the settings of a server that serves a whole package. Tests run in parallel with
// two connection pools each. Autovacuum is off because it would otherwise wake during a long package
// run, which it had no time to do on a server that lived for one test.
const sharedConf = "max_connections = 300\nautovacuum = off\n"

// Main runs a package's tests and then stops the server they shared. A package that uses Migrated
// calls it from TestMain:
//
//	func TestMain(m *testing.M) { testpg.Main(m) }
func Main(m *testing.M) {
	shared.mu.Lock()
	shared.inMain = true
	shared.mu.Unlock()
	code := m.Run()
	shared.mu.Lock()
	defer shared.mu.Unlock()
	if shared.srv != nil {
		if err := shared.srv.stop(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			code = max(code, 1)
		}
	}
	os.Exit(code)
}

// Migrated returns a pgx URL for Superuser on a database of the test's own, bootstrapped and
// migrated to normaliserRev as production is, with the finstore_mcp login on. The database is a
// clone of a template on the server this test binary shares, and is dropped when the test ends.
//
// The databases are separate but the roles are not: they, their settings and their connection
// limits belong to the server. A test that changes a role uses Start. finstore_mcp may have only
// four connections on the whole server, so a test that connects as it must not call t.Parallel,
// and neither must one that runs bootstrap, which rewrites the roles.
func Migrated(t testing.TB, normaliserRev int) string {
	t.Helper()
	ctx := context.Background()
	srv, name, err := shared.clone(ctx, normaliserRev)
	if srv != nil && name != "" {
		// Registered before the test opens anything, so it runs after the test's own clean-up. FORCE
		// ends a session the test left open, and waits until it is gone from the connection limits.
		t.Cleanup(func() {
			if err := srv.admin(ctx, "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
				t.Errorf("drop the test's database: %v", err)
			}
		})
	}
	if err != nil {
		t.Fatalf("migrated test database: %v", err)
	}
	return srv.url(name)
}

// clone makes a database from the template for rev. A returned name may exist even with an error.
func (s *sharedServer) clone(ctx context.Context, rev int) (*server, string, error) {
	template, name, err := s.prepare(ctx, rev)
	if err != nil {
		return nil, "", err
	}
	if err := s.srv.admin(ctx, "CREATE DATABASE "+name+" TEMPLATE "+template); err != nil {
		return s.srv, name, err
	}
	// CREATE DATABASE copies neither the grants on the template database nor its settings (jit).
	// Bootstrap makes both, so it runs again on the clone. It also rewrites the shared roles, to the
	// values they have, and its own lock covers one database only: s.mu keeps two from overlapping.
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.srv, name, bootstrap(ctx, s.srv.url(name))
}

// prepare starts the server and builds the template for rev, each once, and names a new clone.
func (s *sharedServer) prepare(ctx context.Context, rev int) (template, name string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.inMain {
		return "", "", errors.New("the package needs func TestMain(m *testing.M) { testpg.Main(m) } to stop the shared server")
	}
	if !s.started {
		s.started = true
		s.templates = make(map[int]string)
		s.srv, s.err = startServer(sharedConf)
	}
	if s.err != nil {
		return "", "", s.err
	}
	if s.templates[rev] == "" {
		built := fmt.Sprintf("finstore_template_%d", rev)
		if err := s.buildTemplate(ctx, built, rev); err != nil {
			s.err = fmt.Errorf("build the template: %w", err)
			return "", "", s.err
		}
		s.templates[rev] = built
	}
	s.clones++
	return s.templates[rev], fmt.Sprintf("finstore_test_%d", s.clones), nil
}

// buildTemplate creates and migrates database name, then closes it to every connection, the
// superuser's included: a session on a template makes CREATE DATABASE from it fail.
func (s *sharedServer) buildTemplate(ctx context.Context, name string, rev int) error {
	if err := s.srv.admin(ctx, "CREATE DATABASE "+name); err != nil {
		return err
	}
	url := s.srv.url(name)
	if err := bootstrap(ctx, url); err != nil {
		return err
	}
	if err := store.EnableMCPLogin(ctx, url, "mcp-secret"); err != nil {
		return err
	}
	owner, err := userURL(url, store.RoleOwner)
	if err != nil {
		return err
	}
	if err := store.Migrate(ctx, owner, rev); err != nil {
		return err
	}
	return s.srv.admin(ctx, "ALTER DATABASE "+name+" WITH ALLOW_CONNECTIONS false IS_TEMPLATE true")
}

func bootstrap(ctx context.Context, superURL string) error {
	return store.Bootstrap(ctx, superURL, "owner-secret", "app-secret")
}
