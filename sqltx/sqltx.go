package sqltx

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"runtime"
)

// Wrapper defines a way to work with transaction
type Wrapper interface {
	// WithTransaction must use context in order to share transaction
	WithTransaction(ctx context.Context, f func(ctx context.Context) error, opts ...Option) error
	// Connection retrieves database transaction from the given context
	// if there is no transaction then it uses default connection
	Connection(ctx context.Context) Connection
}

// Connection represents a generic interface implemented by both sql.DB and sql.Tx.
type Connection interface {
	ExecContext(ctx context.Context, query string, args ...interface{}) (sql.Result, error)
	PrepareContext(ctx context.Context, query string) (*sql.Stmt, error)
	QueryContext(ctx context.Context, query string, args ...interface{}) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...interface{}) *sql.Row
	QueryRow(query string, args ...any) *sql.Row
	Query(query string, args ...any) (*sql.Rows, error)
	Exec(query string, args ...any) (sql.Result, error)
}

// Logger receives rollback failures as original error objects in the error
// field. Implementations must redact sensitive application data before output.
type Logger interface {
	Warn(msg string, args ...any)
}

// DefaultWrapper implements Wrapper with Connection
type DefaultWrapper struct {
	db     *sql.DB
	logger Logger
	slots  chan struct{} // nil without WithMaxTransactions
}

// NewDefaultWrapper is DefaultWrapper constructor
func NewDefaultWrapper(db *sql.DB, logger Logger, opts ...WrapperOption) *DefaultWrapper {
	g := &DefaultWrapper{db: db, logger: logger}
	for _, opt := range opts {
		opt(g)
	}
	return g
}

// WithTransaction runs f in a transaction or reuses the transaction in ctx.
// Begin and Commit failures match ErrBegin or ErrCommit through errors.Is and
// unwrap to their original causes. An error from f is returned unchanged,
// including when a nested call reuses the transaction.
// A panic in f is recovered after attempting rollback and returned as a *PanicError, which
// unwraps to the panic value when it is an error. Classifiers must check for
// *PanicError before inspecting wrapped error classifications.
func (g *DefaultWrapper) WithTransaction(ctx context.Context, f func(ctx context.Context) error, opts ...Option) (err error) {
	_, alreadyInTx := ctx.Value(txKey{}).(Connection)
	// if transaction already started then just pass existing context (nested transaction)
	// it ignores options
	if alreadyInTx {
		return f(ctx)
	}

	var txOpts *sql.TxOptions
	if len(opts) > 0 {
		txOpts = &sql.TxOptions{}
	}
	for _, opt := range opts {
		opt(txOpts)
	}
	if g.slots != nil {
		select {
		case g.slots <- struct{}{}:
			defer func() { <-g.slots }()
		case <-ctx.Done():
			return &phaseError{phase: ErrBegin, cause: ctx.Err()}
		}
	}
	tx, closeConn, err := g.begin(ctx, txOpts)
	if err != nil {
		return &phaseError{phase: ErrBegin, cause: err}
	}
	defer closeConn()
	c := context.WithValue(ctx, txKey{}, tx)

	defer func() {
		if perr := recover(); perr != nil {
			rbErr := tx.Rollback()
			if rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
				g.logger.Warn("sqltx: transaction rollback failed", "operation", "transaction", "stage", "rollback",
					"reason", "rollback_failed", "outcome", "failed", "trigger", "panic", "error", rbErr)
			}

			err = &PanicError{
				Value: perr,
				Stack: stackTrace(),
			}
		}
	}()

	select {
	default:
	case <-ctx.Done():
		// if context is canceled then transaction is already rolled back
		return ctx.Err()
	}
	err = f(c)
	if err != nil {
		rbErr := tx.Rollback()
		if rbErr != nil && !errors.Is(rbErr, sql.ErrTxDone) {
			g.logger.Warn("sqltx: transaction rollback failed", "operation", "transaction", "stage", "rollback",
				"reason", "rollback_failed", "outcome", "failed", "trigger", "callback", "error", rbErr)
		}
		return err
	}

	cErr := tx.Commit()
	if cErr != nil {
		return &phaseError{phase: ErrCommit, cause: cErr}
	}
	return err
}

// begin starts a transaction. The caller must call closeConn after it has ended the transaction.
func (g *DefaultWrapper) begin(ctx context.Context, opts *sql.TxOptions) (tx *sql.Tx, closeConn func(), err error) {
	if g.slots == nil {
		tx, err = g.db.BeginTx(ctx, opts)
		return tx, func() {}, err
	}

	// When ctx ends, database/sql rolls back in the background. Close of the connection waits for
	// that rollback, so the slot is not free before the transaction has ended.
	//
	// Unlike DB.BeginTx, Conn.BeginTx does not try again when an idle connection turns out to be
	// dead. Every such failure removes one from the pool. At least two retries, as in DB.BeginTx,
	// cover connections that become idle and die after the count.
	for retries := max(g.db.Stats().Idle, 2); ; retries-- {
		conn, err := g.db.Conn(ctx)
		if err != nil {
			return nil, nil, err
		}
		tx, err := conn.BeginTx(ctx, opts)
		if err == nil {
			return tx, func() {
				_ = tx.Rollback() // ends a transaction that runtime.Goexit in the callback left open
				_ = conn.Close()  // fails only if the connection is already closed
			}, nil
		}
		_ = conn.Close()
		if retries == 0 || !errors.Is(err, driver.ErrBadConn) {
			return nil, nil, err
		}
	}
}

func (g *DefaultWrapper) Connection(ctx context.Context) Connection {
	tx, ok := ctx.Value(txKey{}).(Connection)
	if !ok {
		return g.db
	}
	return tx
}

// txKey is the context key for a shared transaction.
type txKey struct{}

func stackTrace() []byte {
	const size = 4096
	buf := make([]byte, size)
	n := runtime.Stack(buf, false)
	return buf[:n]
}
