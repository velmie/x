package sqltx

import "database/sql"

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
// once. A limit below the size of the pool leaves connections to queries that
// run outside transactions.
//
// Other callers of WithTransaction wait for a slot. A caller whose context ends
// first gets an error that matches ErrBegin and the context error. A nested
// call uses the transaction and the slot of the outer one, if it gets the
// context of the callback. With another context it waits for a second slot,
// possibly forever.
//
// WithTransaction returns, and frees its slot, only after the driver has
// finished Commit or Rollback, also when ctx was canceled.
//
// WithMaxTransactions panics if limit is not positive.
func WithMaxTransactions(limit int) WrapperOption {
	if limit <= 0 {
		panic("sqltx: transaction limit must be positive")
	}
	return func(g *DefaultWrapper) {
		g.slots = make(chan struct{}, limit)
	}
}
