// Package pgtest gives each test a PostgreSQL database of its own: on the server the DETECTIVE_TEST_POSTGRES
// connection string names, where the tests may create databases, or else on a throwaway cluster started from the
// PostgreSQL binaries installed here. That cluster runs without fsync and listens only on a Unix socket in a
// temporary directory: no network, no Docker.
//
// A package whose tests use it calls Main from TestMain, which stops the cluster after the tests.
package pgtest

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Scrin/detective/internal/config"
)

// Env names a server for the tests instead of a throwaway cluster, as a libpq URL or key=value string.
const Env = "DETECTIVE_TEST_POSTGRES"

// minVersion is the oldest PostgreSQL Detective supports.
const minVersion = 15

var (
	once     sync.Once
	admin    string // the connection string to the server's postgres database
	startErr error
	stop     func()
	inMain   atomic.Bool
	next     atomic.Int64
)

// Main runs a package's tests, then stops the cluster they started, if they started one.
func Main(m *testing.M) {
	inMain.Store(true)
	code := m.Run()
	if stop != nil {
		stop()
	}
	os.Exit(code)
}

// URL returns the connection string of a new, empty database for t, dropped when t ends.
func URL(t testing.TB) string {
	t.Helper()
	if !inMain.Load() {
		t.Fatal("pgtest: call pgtest.Main from the package's TestMain, so the cluster stops after the tests")
	}
	once.Do(func() { admin, stop, startErr = start() })
	if startErr != nil {
		t.Fatal(startErr)
	}
	ctx := context.Background()
	// Unique across the test processes of `go test ./...`, which can share one server.
	name := fmt.Sprintf("test_%d_%d", os.Getpid(), next.Add(1))
	if err := run(ctx, "CREATE DATABASE "+name); err != nil {
		t.Fatalf("pgtest: %v", err)
	}
	t.Cleanup(func() {
		if err := run(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)"); err != nil {
			t.Errorf("pgtest: %v", err)
		}
	})
	return WithDatabase(admin, name)
}

// Store returns the store settings of a new, empty database for t, dropped when t ends.
func Store(t testing.TB) config.Store {
	t.Helper()
	return config.Store{URL: URL(t), MaxConnections: config.DefaultMaxConnections}
}

// run runs one statement on the server's postgres database.
func run(ctx context.Context, sql string) error {
	c, err := pgx.Connect(ctx, admin)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	_, err = c.Exec(ctx, sql)
	return err
}

// WithDatabase is the connection string s with its database replaced by name.
func WithDatabase(s, name string) string {
	if strings.HasPrefix(s, "postgres://") || strings.HasPrefix(s, "postgresql://") {
		u, err := url.Parse(s)
		if err == nil {
			u.Path = "/" + name
			return u.String()
		}
	}
	return s + " dbname=" + name // in a key=value string, the last value given counts
}

// start finds the server: the one Env names, or a throwaway cluster it starts.
func start() (string, func(), error) {
	if s := os.Getenv(Env); s != "" {
		return WithDatabase(s, "postgres"), nil, nil
	}
	bin, err := binaries()
	if err != nil {
		return "", nil, err
	}
	dir, err := os.MkdirTemp("", "detective-pg-")
	if err != nil {
		return "", nil, err
	}
	// The socket's path, with its name .s.PGSQL.5432, must fit in 107 bytes.
	sock := dir
	if len(sock) > 80 {
		if sock, err = os.MkdirTemp("/tmp", "pg"); err != nil {
			return "", nil, err
		}
	}
	cleanup := func() {
		_ = os.RemoveAll(dir)
		_ = os.RemoveAll(sock)
	}
	data := filepath.Join(dir, "data")
	if out, err := exec.CommandContext(context.Background(), filepath.Join(bin, "initdb"), "-D", data, "-U", "postgres", "-A", "trust", "--no-sync", //nolint:gosec // this machine's PostgreSQL, for tests
		"--no-locale", "-E", "UTF8").CombinedOutput(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("pgtest: initdb: %w: %s", err, out)
	}
	logFile, err := os.Create(filepath.Join(dir, "postgres.log"))
	if err != nil {
		cleanup()
		return "", nil, err
	}
	pg := exec.CommandContext(context.Background(), filepath.Join(bin, "postgres"), "-D", data, "-k", sock, "-c", "listen_addresses=", //nolint:gosec // as above
		"-c", "fsync=off", "-c", "synchronous_commit=off", "-c", "full_page_writes=off",
		"-c", "shared_buffers=16MB", "-c", "max_connections=300")
	pg.Stdout, pg.Stderr = logFile, logFile
	if err := pg.Start(); err != nil {
		cleanup()
		return "", nil, fmt.Errorf("pgtest: postgres: %w", err)
	}
	// exited closes when postgres has stopped, with why in waitErr.
	exited := make(chan struct{})
	var waitErr error
	go func() {
		waitErr = pg.Wait()
		close(exited)
	}()
	stop := func() {
		_ = pg.Process.Signal(os.Interrupt) // a fast shutdown
		select {
		case <-exited:
		case <-time.After(10 * time.Second):
			_ = pg.Process.Kill()
			<-exited
		}
		_ = logFile.Close()
		cleanup()
	}
	conn := fmt.Sprintf("host='%s' user=postgres dbname=postgres sslmode=disable", sock)
	for deadline := time.Now().Add(30 * time.Second); ; {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		c, err := pgx.Connect(ctx, conn)
		cancel()
		if err == nil {
			_ = c.Close(context.Background())
			return conn, stop, nil
		}
		select {
		case <-exited:
			log, _ := os.ReadFile(logFile.Name())
			stop()
			return "", nil, fmt.Errorf("pgtest: postgres stopped while starting: %w: %s", waitErr, log)
		case <-time.After(50 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			stop()
			return "", nil, fmt.Errorf("pgtest: postgres didn't accept connections in 30 s: %w", err)
		}
	}
}

var majorRE = regexp.MustCompile(`/postgresql/(\d+)/bin$`)

// binaries finds the directory of PostgreSQL's server binaries: initdb's on PATH, or the newest of the versioned
// directories Debian and Ubuntu install them in.
func binaries() (string, error) {
	if p, err := exec.LookPath("initdb"); err == nil {
		dir := filepath.Dir(p)
		return dir, checkVersion(dir)
	}
	dirs, _ := filepath.Glob("/usr/lib/postgresql/*/bin")
	sort.Slice(dirs, func(i, j int) bool { return major(dirs[i]) < major(dirs[j]) })
	for i := len(dirs) - 1; i >= 0; i-- {
		if _, err := os.Stat(filepath.Join(dirs[i], "initdb")); err == nil {
			return dirs[i], checkVersion(dirs[i])
		}
	}
	return "", errors.New("pgtest: the store's tests need PostgreSQL: install its server binaries (initdb on PATH, " +
		"or under /usr/lib/postgresql/<version>/bin), or set " + Env + " to a server where the tests may create databases")
}

func major(dir string) int {
	m := majorRE.FindStringSubmatch(dir)
	if m == nil {
		return 0
	}
	n, _ := strconv.Atoi(m[1])
	return n
}

var versionRE = regexp.MustCompile(`\(PostgreSQL\) (\d+)`)

// checkVersion fails for a PostgreSQL older than Detective supports.
func checkVersion(dir string) error {
	out, err := exec.CommandContext(context.Background(), filepath.Join(dir, "postgres"), "--version").Output() //nolint:gosec // this machine's PostgreSQL, for tests
	if err != nil {
		return fmt.Errorf("pgtest: %s: %w", filepath.Join(dir, "postgres"), err)
	}
	m := versionRE.FindSubmatch(out)
	if m == nil {
		return fmt.Errorf("pgtest: can't read the version in %q", out)
	}
	if n, _ := strconv.Atoi(string(m[1])); n < minVersion {
		return fmt.Errorf("pgtest: PostgreSQL %d in %s is older than the %d Detective supports", n, dir, minVersion)
	}
	return nil
}
