//go:build integration

package examples_test

import (
	"context"
	"database/sql"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	driver "github.com/go-sql-driver/mysql"
	"github.com/pressly/goose/v3"
	"github.com/pressly/goose/v3/lock"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/wait"

	"github.com/velmie/x/svc/sqlconnection/mysql"
)

const (
	mysqlImage    = "mysql:8.0.46"
	mysqlPort     = "3306/tcp"
	mysqlPassword = "example-only"
)

var _ lock.SessionLocker = mysql.MigrationLocker{}

func TestMigrationLocker(t *testing.T) {
	server := startMySQL(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	locker := mysql.MigrationLocker{}

	t.Run("concurrent Goose runs migrate an empty database once", func(t *testing.T) {
		server.createDatabase(ctx, t, "goose_runs")
		files := fstest.MapFS{
			// Runs that lose the race to create the Goose version table try again after one second.
			// The pause keeps the first run busy until then.
			"1_books.sql": {
				Data: []byte("-- +goose Up\nDO SLEEP(2);\nCREATE TABLE books (id INT PRIMARY KEY);\n"),
			},
			"2_orders.sql": {
				Data: []byte("-- +goose Up\nCREATE TABLE orders (id INT PRIMARY KEY);\n"),
			},
		}
		const runs = 3
		var (
			group   sync.WaitGroup
			applied [runs]int
			errs    [runs]error
		)
		for run := range runs {
			db := server.open(t, "goose_runs")
			// The lock and the SQL migrations share one connection.
			db.SetMaxOpenConns(1)
			provider, err := goose.NewProvider(
				goose.DialectMySQL,
				db,
				files,
				goose.WithDisableGlobalRegistry(true),
				goose.WithSessionLocker(locker),
			)
			require.NoError(t, err)
			group.Go(func() {
				results, err := provider.Up(ctx)
				applied[run], errs[run] = len(results), err
			})
		}
		group.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		// One run applies every migration, the others find nothing to do.
		require.ElementsMatch(t, []int{len(files), 0, 0}, applied[:])
		var rows, versions int
		err := server.open(t, "goose_runs").
			QueryRowContext(ctx, "SELECT COUNT(*), COUNT(DISTINCT version_id) FROM goose_db_version").
			Scan(&rows, &versions)
		require.NoError(t, err)
		require.Equal(t, versions, rows)
	})

	t.Run("wait ends with the context or the release", func(t *testing.T) {
		server.createDatabase(ctx, t, "waiting")
		holder, waiter := server.connect(ctx, t, "waiting"), server.connect(ctx, t, "waiting")
		require.NoError(t, locker.SessionLock(ctx, holder))
		requireBusy(ctx, t, waiter)
		require.NoError(t, locker.SessionUnlock(ctx, holder))
		require.NoError(t, locker.SessionLock(ctx, waiter))
	})

	t.Run("closed connection frees the lock", func(t *testing.T) {
		server.createDatabase(ctx, t, "closed")
		holder, waiter := server.connect(ctx, t, "closed"), server.connect(ctx, t, "closed")
		require.NoError(t, locker.SessionLock(ctx, holder))
		var id int64
		require.NoError(t, holder.QueryRowContext(ctx, "SELECT CONNECTION_ID()").Scan(&id))
		_, err := server.admin.ExecContext(ctx, "KILL ?", id)
		require.NoError(t, err)
		require.NoError(t, locker.SessionLock(ctx, waiter))
		require.Error(t, locker.SessionUnlock(ctx, holder))
	})

	t.Run("release reports a lock that is not held", func(t *testing.T) {
		server.createDatabase(ctx, t, "not_held")
		conn := server.connect(ctx, t, "not_held")
		require.Error(t, locker.SessionUnlock(ctx, conn))
		require.NoError(t, conn.PingContext(ctx))
	})

	t.Run("databases of one server do not block each other", func(t *testing.T) {
		// MySQL allows 64 characters in a database name and in a lock name.
		long := strings.Repeat("d", 63)
		for _, name := range []string{"first", "second", "third-База", long + "1", long + "2"} {
			server.createDatabase(ctx, t, name)
			require.NoError(t, locker.SessionLock(ctx, server.connect(ctx, t, name)), name)
			requireBusy(ctx, t, server.connect(ctx, t, name))
		}
	})

	t.Run("lock name shows the database", func(t *testing.T) {
		server.createDatabase(ctx, t, "named")
		conn := server.connect(ctx, t, "named")
		require.NoError(t, locker.SessionLock(ctx, conn))
		var held bool
		err := conn.QueryRowContext(ctx, "SELECT IS_USED_LOCK('goose_migrations:named') = CONNECTION_ID()").Scan(&held)
		require.NoError(t, err)
		require.True(t, held)
	})

	t.Run("connection without a database is rejected", func(t *testing.T) {
		require.Error(t, locker.SessionLock(ctx, server.connect(ctx, t, "")))
	})
}

// requireBusy checks that the wait for a held lock ends together with its context.
func requireBusy(ctx context.Context, t *testing.T, conn *sql.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
	defer cancel()
	require.ErrorIs(t, mysql.MigrationLocker{}.SessionLock(ctx, conn), context.DeadlineExceeded)
}

type mysqlServer struct {
	address string
	admin   *sql.DB
}

func startMySQL(t *testing.T) *mysqlServer {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	container, err := testcontainers.Run(
		ctx,
		mysqlImage,
		testcontainers.WithEnv(map[string]string{
			"MYSQL_ROOT_PASSWORD": mysqlPassword,
		}),
		testcontainers.WithExposedPorts(mysqlPort),
		testcontainers.WithWaitStrategyAndDeadline(
			2*time.Minute,
			wait.ForLog("port: 3306  MySQL Community Server"),
			wait.ForListeningPort(mysqlPort),
		),
	)
	testcontainers.CleanupContainer(t, container)
	require.NoError(t, err)
	address, err := container.PortEndpoint(ctx, mysqlPort, "")
	require.NoError(t, err)
	server := &mysqlServer{
		address: address,
	}
	server.admin = server.open(t, "")
	require.NoError(t, server.admin.PingContext(ctx))

	return server
}

func (s *mysqlServer) createDatabase(ctx context.Context, t *testing.T, name string) {
	t.Helper()
	_, err := s.admin.ExecContext(ctx, "CREATE DATABASE `"+name+"`")
	require.NoError(t, err)
}

// connect returns a separate session whose current database is the named one.
func (s *mysqlServer) connect(ctx context.Context, t *testing.T, database string) *sql.Conn {
	t.Helper()
	conn, err := s.open(t, database).Conn(ctx)
	require.NoError(t, err)

	return conn
}

func (s *mysqlServer) open(t *testing.T, database string) *sql.DB {
	t.Helper()
	cfg := driver.NewConfig()
	cfg.User = "root"
	cfg.Passwd = mysqlPassword
	cfg.Net = "tcp"
	cfg.Addr = s.address
	cfg.DBName = database
	connector, err := driver.NewConnector(cfg)
	require.NoError(t, err)
	db := sql.OpenDB(connector)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	return db
}
