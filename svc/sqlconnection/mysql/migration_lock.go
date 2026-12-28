package mysql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

const (
	// The lock name contains the current database, because GET_LOCK names are shared by the whole server.
	// MySQL limits a lock name to 64 characters, so a database name over 47 is replaced with a hash.
	// Keep the name: service versions with different names could migrate one database at the same time.
	migrationLockName = "CONCAT('goose_migrations:', " +
		"IF(CHAR_LENGTH(DATABASE()) <= 47, DATABASE(), LEFT(SHA2(DATABASE(), 256), 32)))"
	acquireMigrationLock = "SELECT GET_LOCK(" + migrationLockName + ", 0)"
	releaseMigrationLock = "SELECT RELEASE_LOCK(" + migrationLockName + ")"

	migrationLockRetryInterval  = time.Second
	migrationLockReleaseTimeout = 10 * time.Second
)

var errMigrationLockLost = errors.New("the connection no longer holds the lock")

// MigrationLocker lets one process at a time migrate a database. It implements the SessionLocker
// interface of [Goose], so a service passes it to the provider:
//
//	goose.WithSessionLocker(mysql.MigrationLocker{})
//
// Call GetDBVersion of the provider before Up, UpTo or UpByOne: it creates the Goose version table
// under the lock, while these calls alone would create it before taking the lock.
//
// The lock is a MySQL GET_LOCK named after the current database of the connection. It needs no table
// or second connection, and MySQL frees it when the connection closes. The lock works within one
// server: run all migrations of a database on the same primary.
//
// [Goose]: https://pkg.go.dev/github.com/pressly/goose/v3/lock
type MigrationLocker struct{}

// SessionLock waits until conn holds the lock. Only the end of ctx limits the wait.
func (MigrationLocker) SessionLock(ctx context.Context, conn *sql.Conn) error {
	for {
		// GET_LOCK returns at once: a wait inside MySQL could exceed the driver's read timeout.
		var acquired bool
		if err := conn.QueryRowContext(ctx, acquireMigrationLock).Scan(&acquired); err != nil {
			return fmt.Errorf("acquire migration lock: %w", err)
		}
		if acquired {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for another migration to finish: %w", ctx.Err())
		case <-time.After(migrationLockRetryInterval):
		}
	}
}

// SessionUnlock releases the lock. It fails when conn no longer holds the lock, for example because
// the connection closed: another process could already have started its migrations.
func (MigrationLocker) SessionUnlock(ctx context.Context, conn *sql.Conn) error {
	ctx, cancel := context.WithTimeout(ctx, migrationLockReleaseTimeout)
	defer cancel()
	var released sql.NullBool
	if err := conn.QueryRowContext(ctx, releaseMigrationLock).Scan(&released); err != nil {
		return fmt.Errorf("release migration lock: %w", err)
	}
	if !released.Bool {
		return fmt.Errorf("release migration lock: %w", errMigrationLockLost)
	}

	return nil
}
