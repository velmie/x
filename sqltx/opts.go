package sqltx

import (
	"database/sql"
	"time"
)

// Option is a function type that modifies the transaction options.
type Option func(opts *sql.TxOptions)

// ReadOnly returns an Option to set the transaction as read-only.
func ReadOnly() Option {
	return func(opts *sql.TxOptions) {
		// Setting the transaction to be read-only.
		opts.ReadOnly = true
	}
}

// WithIsolationLevel returns an Option to set the isolation level for the transaction.
// The 'level' parameter specifies the desired isolation level.
func WithIsolationLevel(level sql.IsolationLevel) Option {
	return func(opts *sql.TxOptions) {
		opts.Isolation = level
	}
}

// WrapperOption configures a DefaultWrapper for all its transactions.
type WrapperOption func(g *DefaultWrapper)

// WithMaxTransactions lets at most limit transactions of the wrapper run at
// once. Other callers of WithTransaction wait until a transaction finishes. A
// caller whose context ends first gets an error that matches ErrBegin and the
// context error. A nested call reuses the transaction in its context and does
// not wait. It must get the context of the callback: with another context it
// waits for a place of its own, possibly forever.
//
// Together with WithDetachedTransactions, a limit below the size of the pool
// leaves connections to queries that run outside transactions. Without that option, a
// canceled transaction can return its place slightly before its connection. With
// it, this can still happen when the context ends just as the transaction begins,
// so leave some connections spare.
//
// WithMaxTransactions panics if limit is not positive.
func WithMaxTransactions(limit int) WrapperOption {
	if limit <= 0 {
		panic("sqltx: transaction limit must be positive")
	}
	return func(g *DefaultWrapper) {
		g.places = make(chan struct{}, limit)
	}
}

// WithDetachedTransactions keeps a transaction that has begun from being
// interrupted when the context of its caller ends. The whole callback runs on
// with a context that ends only when timeout expires. After it returns, the
// transaction of a caller that has left is rolled back, even if the callback
// succeeded, and WithTransaction returns the caller's context error, joined with
// the error of the callback if it failed for another reason.
//
// timeout limits Begin and the callback together. It does not include the wait
// for a place under WithMaxTransactions. The callback must pass its context to
// every query. Commit and Rollback of database/sql take no context: how long
// they can wait for the database depends on the network timeouts of the driver.
//
// WithDetachedTransactions panics if timeout is not positive.
func WithDetachedTransactions(timeout time.Duration) WrapperOption {
	if timeout <= 0 {
		panic("sqltx: transaction timeout must be positive")
	}
	return func(g *DefaultWrapper) {
		g.detachedTimeout = timeout
	}
}
