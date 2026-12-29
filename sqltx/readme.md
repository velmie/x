# sqltx - SQL Transaction Wrapper

`sqltx` is a Go package that provides a convenient way to work with SQL transactions in the context of the application.
It offers a way to wrap and share transactions within a context, as well as retrieve connections.

## Features

- Context-aware transaction management
- Supports nested transactions
- Panic recovery within transactions
- Returned transaction errors and structured rollback diagnostics
- Optional limit on the number of transactions at once


## Usage

### Creating a Default Wrapper

```go
db, err := sql.Open("driver", "your-database-connection-string")
if err != nil {
	log.Fatal(err)
}

logger := yourLoggerImplementation{}

wrapper := sqltx.NewDefaultWrapper(db, logger)
```

### Running transaction

To run a function within a transaction:

```go
err := wrapper.WithTransaction(ctx, func(ctx context.Context) error {
	// your database operations here
	// use wrapper.Connection(ctx) to get the current connection (db or transaction)
	return nil
})

if err != nil {
	log.Println("Error while performing transaction:", err)
}
```

This function will:

* Start a new transaction if there is not an ongoing one in the context.
* Use the ongoing transaction if there is one.
* Handle panics and rollbacks gracefully.
* Commit the transaction if no error returned.
* Rollback the transaction if the callback returns an error.

### Limiting transactions

```go
wrapper := sqltx.NewDefaultWrapper(db, logger, sqltx.WithMaxTransactions(15))
```

At most 15 transactions of this wrapper run at once. Create one wrapper for the pool and
share it. A limit below the pool size leaves connections to queries outside transactions.

- Other calls wait for a slot until their context ends. The error then matches `ErrBegin`
  and the context error.
- A nested call uses the slot of the outer transaction. Pass it the context of the
  callback: with another context it waits for a second slot, possibly forever.
- Cancellation works as in `database/sql`. The only difference is that `WithTransaction`
  returns, and frees its slot, after the driver has finished the rollback, however long
  that takes. If the rollback loses the connection, `database/sql` can still be closing it
  at that moment.

The limit counts transactions of the client. A database can go on with a statement after
its client has canceled it: `go-sql-driver/mysql` closes the connection, but MySQL keeps
waiting for a row lock until `innodb_lock_wait_timeout`. Limit such waits in the database.

### Distinguishing transaction failures

Use `errors.Is(err, sqltx.ErrBegin)` to identify a failure to begin a transaction,
and `errors.Is(err, sqltx.ErrCommit)` to identify a failure returned by `Commit`.
Both errors unwrap to the original cause, so `errors.Is` and `errors.As` also
work for driver errors and context cancellation.

```go
var panicErr *sqltx.PanicError
switch {
case errors.As(err, &panicErr):
	// Treat the panic as an internal failure before inspecting its cause.
case errors.Is(err, sqltx.ErrBegin):
	// The transaction did not begin and the callback was not called.
case errors.Is(err, sqltx.ErrCommit):
	// Commit failed. The transaction outcome needs application-specific handling.
case err != nil:
	// Handle the callback error or another transaction-lifetime error.
}
```

A commit failure is not proof that the transaction rolled back and is not, by
itself, permission to retry the operation. A driver may report a failure after
the server has committed the transaction.

An error returned by the callback is passed through unchanged. Nested calls
reuse the outer transaction without adding a Begin or Commit phase. If the
callback itself returns an error containing a phase marker, that marker remains
part of its error chain.

Begin errors are now wrapped. Consumers that compared `err == cause` must use
`errors.Is(err, cause)` instead. Existing function signatures and interfaces are
unchanged.

Cancellation is classified by the operation that observes it. A canceled
`BeginTx` matches `ErrBegin`. Cancellation after Begin but before the callback
returns `ctx.Err()` directly. A callback error stays unchanged. An error from
Commit matches `ErrCommit`, including a context error or `sql.ErrTxDone` caused
by cancellation racing with `database/sql` rollback.

Rollback failures are logged once with `operation=transaction`, `stage=rollback`,
the callback or panic trigger, and the original error object in `error`.
`sql.ErrTxDone` means the transaction already ended and is not logged as a new
rollback failure. The callback error is still returned unchanged. A recovered
panic whose value implements `error` preserves that cause for `errors.Is/As`.
The supplied logger must redact sensitive application data before output while
retaining useful failure details. Begin and Commit failures are returned for the
caller to handle and log.

### Panics

When a transaction callback panics, `WithTransaction` attempts to roll back and
returns a `*sqltx.PanicError` instead of re-panicking. Its `Value` is the
original recovered value and `Stack` contains up to 4096 bytes of the panicking
goroutine's stack. `Error()` keeps the existing `panic recovered:\n<value>\n<stack>`
format so logs retain the stack. The value and stack may contain sensitive data;
the application owns redaction before logging or returning a public response.

If the recovered value implements `error`, `Unwrap` exposes it through
`errors.Is` and `errors.As`. Classifiers must check for `*sqltx.PanicError`
first and treat it as an internal failure before checking wrapped business
classifications. Nested calls reuse the outer transaction, which performs the
recovery and rollback. A rollback failure is logged and does not replace the
panic error.

### Change notes

- `NewDefaultWrapper` accepts options. Existing calls keep their behavior. Only code that
  uses the function as a value of its previous type needs a change.
- Recovered panics now return `*sqltx.PanicError` while preserving the error text
  and wrapped cause.
- The rollback warning message is now `sqltx: transaction rollback failed`.
  Its structured fields are unchanged.

### Getting the Current Connection

```go
conn := wrapper.Connection(ctx)
```
