package sqltx

import (
	"context"
	"database/sql"
	"errors"
	"runtime"
	"time"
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

// Logger receives rollback failures, and callback errors of callers that have
// left, as original error objects in the error field. Implementations must redact
// sensitive application data before output.
type Logger interface {
	Warn(msg string, args ...any)
}

// DefaultWrapper implements Wrapper with Connection
type DefaultWrapper struct {
	db              *sql.DB
	logger          Logger
	places          chan struct{} // nil without WithMaxTransactions
	detachedTimeout time.Duration // zero without WithDetachedTransactions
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
// WithMaxTransactions and WithDetachedTransactions change when it waits and how
// it treats a canceled ctx.
func (g *DefaultWrapper) WithTransaction(ctx context.Context, f func(ctx context.Context) error, opts ...Option) error {
	_, alreadyInTx := ctx.Value(txKey{}).(Connection)
	// if transaction already started then just pass existing context (nested transaction)
	// it ignores options
	if alreadyInTx {
		return f(ctx)
	}

	if g.places != nil {
		select {
		case g.places <- struct{}{}:
			defer func() { <-g.places }()
		case <-ctx.Done():
			return &phaseError{phase: ErrBegin, cause: ctx.Err()}
		}
	}

	var txOpts *sql.TxOptions
	if len(opts) > 0 {
		txOpts = &sql.TxOptions{}
	}
	for _, opt := range opts {
		opt(txOpts)
	}
	if g.detachedTimeout > 0 {
		return g.runDetached(ctx, f, txOpts)
	}
	tx, err := g.db.BeginTx(ctx, txOpts)
	if err != nil {
		return &phaseError{phase: ErrBegin, cause: err}
	}
	if ctx.Err() != nil {
		// if context is canceled then transaction is already rolled back
		return ctx.Err()
	}
	return g.finish(tx, func() error {
		return f(context.WithValue(ctx, txKey{}, tx))
	})
}

// runDetached runs f in a transaction that ends only when finish ends it. If
// the context given to BeginTx ended first, database/sql would roll back in the
// background, and WithTransaction would return before the connection is free.
func (g *DefaultWrapper) runDetached(ctx context.Context, f func(ctx context.Context) error, txOpts *sql.TxOptions) error {
	if ctx.Err() != nil {
		return &phaseError{phase: ErrBegin, cause: ctx.Err()}
	}
	deadline := time.Now().Add(g.detachedTimeout)
	lifetime, end := context.WithCancel(context.WithoutCancel(ctx))
	defer end()

	// Until the transaction begins, ctx and the deadline interrupt it as usual.
	beginCtx, cancelBegin := context.WithDeadline(ctx, deadline)
	defer cancelBegin()
	stop := context.AfterFunc(beginCtx, end)
	tx, err := g.db.BeginTx(lifetime, txOpts)
	if !stop() { // ctx or the deadline ended the transaction
		ctxErr := beginCtx.Err()
		switch {
		case err == nil:
			g.rollback(tx, "begin")
			err = ctxErr
		case errors.Is(err, ctxErr):
		case errors.Is(err, context.Canceled): // the deadline has expired, but the driver saw only that end was called
			err = ctxErr
		default:
			err = errors.Join(ctxErr, err)
		}
	}
	if err != nil {
		return &phaseError{phase: ErrBegin, cause: err}
	}

	txCtx, cancel := context.WithDeadline(context.WithValue(lifetime, txKey{}, tx), deadline)
	defer cancel()
	return g.finish(tx, func() error {
		err := f(txCtx)
		if ctx.Err() != nil { // the caller has left: roll back even if f succeeded
			if errors.Is(err, ctx.Err()) {
				return err
			}
			if err != nil { // nobody waits for this error, and it must not turn the cancellation into a failure
				g.logger.Warn("sqltx: callback failed after its caller left", "operation", "transaction", "stage", "callback",
					"reason", "callback_failed", "outcome", "failed", "error", err)
			}
			return ctx.Err()
		}
		if err == nil {
			return txCtx.Err()
		}
		return err
	})
}

// finish runs f, commits tx if f succeeds and rolls it back otherwise.
func (g *DefaultWrapper) finish(tx *sql.Tx, f func() error) (err error) {
	defer func() {
		if perr := recover(); perr != nil {
			g.rollback(tx, "panic")
			err = &PanicError{
				Value: perr,
				Stack: stackTrace(),
			}
		}
	}()

	if err = f(); err != nil {
		g.rollback(tx, "callback")
		return err
	}
	if err = tx.Commit(); err != nil {
		return &phaseError{phase: ErrCommit, cause: err}
	}
	return nil
}

func (g *DefaultWrapper) rollback(tx *sql.Tx, trigger string) {
	err := tx.Rollback()
	// Rollback takes no context. A context error means that the driver closed the
	// connection when the context of the transaction ended.
	ended := errors.Is(err, sql.ErrTxDone) || err == context.Canceled || err == context.DeadlineExceeded
	if err != nil && !ended {
		g.logger.Warn("sqltx: transaction rollback failed", "operation", "transaction", "stage", "rollback",
			"reason", "rollback_failed", "outcome", "failed", "trigger", trigger, "error", err)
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
