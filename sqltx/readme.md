# sqltx - SQL Transaction Wrapper

`sqltx` is a Go package that provides a convenient way to work with SQL transactions in the context of the application.
It offers a way to wrap and share transactions within a context, as well as retrieve connections.

## Features

- Context-aware transaction management
- Supports nested transactions
- Panic recovery within transactions
- Returned transaction errors and structured rollback diagnostics
- Optional limits on the number and duration of transactions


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

Options of `NewDefaultWrapper` apply to all transactions of the wrapper. Create one
wrapper for the pool and share it:

```go
wrapper := sqltx.NewDefaultWrapper(db, logger,
	sqltx.WithMaxTransactions(15),
	sqltx.WithDetachedTransactions(10*time.Second),
)
```

`WithMaxTransactions(limit)` runs at most `limit` transactions at once. Other calls
wait until a transaction finishes or their context ends, and then return an error that
matches `ErrBegin` and the context error. A nested call reuses the outer transaction
and does not wait. Pass it the context of the callback: with another context it waits
for a place of its own, possibly forever. Together with `WithDetachedTransactions`, a
limit below the pool size leaves connections to queries outside transactions. Without that
option, a canceled transaction can return its place slightly before its connection. With it,
this can still happen when the context ends just as the transaction begins: the limit is then
exceeded until that transaction is rolled back. Leave some connections spare.

`WithDetachedTransactions(timeout)` lets a transaction that has begun run on when the
caller's context ends:

- Until the transaction begins, the end of the caller's context interrupts the call as usual.
- After that, the callback gets a context that keeps the caller's values and ends only
  when `timeout` expires, even if the caller has a longer deadline. Pass this context to
  every query. The whole callback runs to its end, including calls outside the database.
- If the caller's context has ended when the callback returns, the transaction is rolled
  back even if the callback succeeded, and `WithTransaction` returns the caller's context
  error. If the callback failed for another reason, its error is logged as the warning
  `sqltx: callback failed after its caller left`. A panic is still returned as a `*PanicError`.
- If Begin fails for another reason just as the context ends, `ErrBegin` keeps both errors.
- If `timeout` has expired and the caller is still waiting, the transaction is rolled back.
  The result is the callback error, or `context.DeadlineExceeded` if the callback returned nil.

`timeout` covers Begin and the callback, but not the wait for a place and not Commit or
Rollback. `database/sql` gives these two no context, so only the driver limits how long
they wait for the database. Set its network timeout, for example `readTimeout` in
`go-sql-driver/mysql`. It must be longer than the slowest statement. Once the callback
has started, `WithTransaction` returns, and frees its place, only after Commit or Rollback
has finished.

Both options panic if their argument is not positive.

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

An error returned by the callback is passed through unchanged, unless the caller of a
transaction with `WithDetachedTransactions` has left. Nested calls
reuse the outer transaction without adding a Begin or Commit phase. If the
callback itself returns an error containing a phase marker, that marker remains
part of its error chain.

Begin errors are now wrapped. Consumers that compared `err == cause` must use
`errors.Is(err, cause)` instead. Existing function signatures and interfaces are
unchanged.

Cancellation is classified by the operation that observes it. A canceled
`BeginTx` matches `ErrBegin`. By default, cancellation after Begin but before the callback
returns `ctx.Err()` directly. A callback error stays unchanged. An error from
Commit matches `ErrCommit`, including a context error or `sql.ErrTxDone` caused
by cancellation racing with `database/sql` rollback.

Rollback failures are logged once with `operation=transaction`, `stage=rollback`,
the callback, panic or begin trigger, and the original error object in `error`.
`sql.ErrTxDone`, `context.Canceled` and `context.DeadlineExceeded` mean the transaction
already ended and are not logged as a new rollback failure. The callback error is still returned unchanged. A recovered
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
