package sqltx_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/velmie/x/sqltx"
)

const (
	longTimeout  = time.Hour
	shortTimeout = 50 * time.Millisecond
)

func TestWithMaxTransactions_WaitsForPlace(t *testing.T) {
	server := new(fakeServer)
	wrapper, _ := newFakeWrapper(t, server, sqltx.WithMaxTransactions(1), sqltx.WithDetachedTransactions(longTimeout))
	started, finish := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- wrapper.WithTransaction(context.Background(), func(context.Context) error {
			close(started)
			<-finish
			return nil
		})
	}()
	<-started

	ctx, cancel := context.WithTimeout(context.Background(), shortTimeout)
	defer cancel()
	err := wrapper.WithTransaction(ctx, func(context.Context) error {
		t.Error("callback ran above the limit")
		return nil
	})
	require.ErrorIs(t, err, sqltx.ErrBegin)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.EqualValues(t, 1, server.begins.Load())

	waiting := &waitingContext{
		Context: context.Background(),
		waiting: make(chan struct{}),
	}
	second := make(chan error, 1)
	deadlines := make(chan time.Time, 1)
	go func() {
		second <- wrapper.WithTransaction(waiting, func(ctx context.Context) error {
			deadline, _ := ctx.Deadline()
			deadlines <- deadline
			return nil
		})
	}()
	<-waiting.waiting
	finished := time.Now()
	close(finish)
	require.NoError(t, <-first)
	require.NoError(t, <-second)
	require.False(t, (<-deadlines).Before(finished.Add(longTimeout)), "the timeout must not include the wait")
	require.EqualValues(t, 2, server.commits.Load())
}

func TestWithMaxTransactions_NestedCallReusesPlace(t *testing.T) {
	for name, opts := range map[string][]sqltx.WrapperOption{
		"attached": {sqltx.WithMaxTransactions(1)},
		"detached": {sqltx.WithMaxTransactions(1), sqltx.WithDetachedTransactions(longTimeout)},
	} {
		t.Run(name, func(t *testing.T) {
			server := new(fakeServer)
			wrapper, _ := newFakeWrapper(t, server, opts...)
			cause := errors.New("rejected")
			err := wrapper.WithTransaction(context.Background(), func(ctx context.Context) error {
				outer := wrapper.Connection(ctx)
				nested, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				return wrapper.WithTransaction(nested, func(ctx context.Context) error {
					require.Same(t, outer, wrapper.Connection(ctx))
					return cause
				})
			})
			require.Same(t, cause, err)
			require.EqualValues(t, 1, server.begins.Load())
			require.EqualValues(t, 1, server.rollbacks.Load())
		})
	}
}

func TestWithMaxTransactions_ReturnsPlace(t *testing.T) {
	server := new(fakeServer)
	wrapper, _ := newFakeWrapper(t, server, sqltx.WithMaxTransactions(1))
	for _, callback := range []func(context.Context) error{
		func(context.Context) error { return errors.New("rejected") },
		func(context.Context) error { panic("rejected") },
		func(context.Context) error { return nil },
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err := wrapper.WithTransaction(ctx, callback)
		cancel()
		require.NotErrorIs(t, err, sqltx.ErrBegin)
	}
	require.EqualValues(t, 2, server.rollbacks.Load())
	require.EqualValues(t, 1, server.commits.Load())
}

func TestWithDetachedTransactions_CallerLeavesDuringQuery(t *testing.T) {
	failure := errors.New("query failed")
	canceled := fmt.Errorf("query: %w", context.Canceled)
	for name, test := range map[string]struct {
		answer error
		want   error
		logged []string
	}{
		"succeeded": {answer: nil, want: context.Canceled},
		"canceled":  {answer: canceled, want: canceled},
		"failed": {
			answer: failure, want: context.Canceled, logged: []string{"sqltx: callback failed after its caller left"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			started, answers := make(chan struct{}), make(chan error, 1)
			server := &fakeServer{
				exec: func(ctx context.Context) error {
					close(started)
					select {
					case err := <-answers:
						return err
					case <-ctx.Done():
						t.Error("the query was interrupted")
						return ctx.Err()
					}
				},
			}
			logger := &rollbackLogger{}
			db := sql.OpenDB(server)
			defer func() { require.NoError(t, db.Close()) }()
			wrapper := sqltx.NewDefaultWrapper(db, logger, sqltx.WithDetachedTransactions(longTimeout))
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			result := make(chan error, 1)
			go func() {
				result <- wrapper.WithTransaction(ctx, func(ctx context.Context) error {
					return execute(ctx, wrapper)
				})
			}()
			<-started
			leave()
			answers <- test.answer
			require.Equal(t, test.want, <-result)
			require.Equal(t, test.logged, logger.messages)
			if test.logged != nil {
				require.Same(t, failure, logger.records[0]["error"])
			}
			require.Zero(t, server.commits.Load())
			require.EqualValues(t, 1, server.rollbacks.Load())
			require.Zero(t, server.closes.Load(), "the connection must stay in the pool")
			require.Zero(t, db.Stats().InUse)
		})
	}
}

func TestWithDetachedTransactions_KeepsContextValues(t *testing.T) {
	type key struct{}
	server := new(fakeServer)
	wrapper, _ := newFakeWrapper(t, server, sqltx.WithDetachedTransactions(longTimeout))
	err := wrapper.WithTransaction(context.WithValue(context.Background(), key{}, "value"), func(ctx context.Context) error {
		require.Equal(t, "value", ctx.Value(key{}))
		return nil
	})
	require.NoError(t, err)
	require.EqualValues(t, 1, server.commits.Load())
}

func TestWithDetachedTransactions_PanicAfterCallerLeaves(t *testing.T) {
	server := new(fakeServer)
	wrapper, _ := newFakeWrapper(t, server, sqltx.WithDetachedTransactions(longTimeout))
	ctx, leave := context.WithCancel(context.Background())
	err := wrapper.WithTransaction(ctx, func(context.Context) error {
		leave()
		panic("rejected")
	})
	var panicErr *sqltx.PanicError
	require.ErrorAs(t, err, &panicErr)
	require.EqualValues(t, 1, server.rollbacks.Load())
}

func TestWithDetachedTransactions_Timeout(t *testing.T) {
	for name, result := range map[string]func(error) error{
		"query error":   func(err error) error { return err },
		"ignored error": func(error) error { return nil },
	} {
		t.Run(name, func(t *testing.T) {
			server := &fakeServer{
				exec: func(ctx context.Context) error {
					<-ctx.Done()
					return ctx.Err()
				},
			}
			wrapper, db := newFakeWrapper(t, server, sqltx.WithDetachedTransactions(shortTimeout))
			err := wrapper.WithTransaction(context.Background(), func(ctx context.Context) error {
				return result(execute(ctx, wrapper))
			})
			require.Equal(t, context.DeadlineExceeded, err)
			require.Zero(t, server.commits.Load())
			require.EqualValues(t, 1, server.rollbacks.Load())
			require.Zero(t, db.Stats().InUse)
		})
	}
}

func TestWithDetachedTransactions_InterruptsBegin(t *testing.T) {
	failure := errors.New("begin failed")
	interrupted := func(ctx context.Context) error { return ctx.Err() }
	dialing := func(ctx context.Context) error { return fmt.Errorf("dial: %w", ctx.Err()) }
	failed := func(context.Context) error { return failure }
	for name, test := range map[string]struct {
		timeout time.Duration
		leave   bool
		answer  func(context.Context) error
		want    error // the cause inside ErrBegin
	}{
		"caller leaves": {
			timeout: longTimeout, leave: true, answer: interrupted, want: context.Canceled,
		},
		"caller leaves while dialing": {
			timeout: longTimeout, leave: true, answer: dialing, want: fmt.Errorf("dial: %w", context.Canceled),
		},
		"caller leaves and begin fails": {
			timeout: longTimeout, leave: true, answer: failed, want: errors.Join(context.Canceled, failure),
		},
		"timeout": {
			timeout: shortTimeout, answer: interrupted, want: context.DeadlineExceeded,
		},
		"timeout while dialing": {
			timeout: shortTimeout, answer: dialing, want: context.DeadlineExceeded,
		},
		"timeout and begin fails": {
			timeout: shortTimeout, answer: failed, want: errors.Join(context.DeadlineExceeded, failure),
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			server := &fakeServer{
				begin: func(ctx context.Context) error {
					if test.leave {
						leave()
					}
					<-ctx.Done()
					return test.answer(ctx)
				},
			}
			wrapper, db := newFakeWrapper(t, server, sqltx.WithDetachedTransactions(test.timeout))
			err := wrapper.WithTransaction(ctx, unexpectedCallback(t))
			require.ErrorIs(t, err, sqltx.ErrBegin)
			require.Equal(t, test.want, errors.Unwrap(err))
			require.Zero(t, db.Stats().InUse)
		})
	}
}

func TestWithDetachedTransactions_CallerLeavesBeforeCallback(t *testing.T) {
	t.Run("before begin", func(t *testing.T) {
		server := new(fakeServer)
		wrapper, _ := newFakeWrapper(t, server, sqltx.WithMaxTransactions(1), sqltx.WithDetachedTransactions(longTimeout))
		ctx, leave := context.WithCancel(context.Background())
		leave()
		for i := 0; i < 100; i++ {
			err := wrapper.WithTransaction(ctx, unexpectedCallback(t))
			require.ErrorIs(t, err, sqltx.ErrBegin)
			require.ErrorIs(t, err, context.Canceled)
		}
		require.Zero(t, server.begins.Load())
	})
	t.Run("while begin succeeds", func(t *testing.T) {
		ctx, leave := context.WithCancel(context.Background())
		server := &fakeServer{
			begin: func(context.Context) error {
				leave()
				return nil
			},
		}
		wrapper, db := newFakeWrapper(t, server, sqltx.WithDetachedTransactions(longTimeout))
		err := wrapper.WithTransaction(ctx, unexpectedCallback(t))
		require.ErrorIs(t, err, sqltx.ErrBegin)
		require.ErrorIs(t, err, context.Canceled)
		// database/sql can finish the rollback after the call has returned.
		require.Eventually(t, func() bool {
			return db.Stats().InUse == 0 && server.rollbacks.Load() == 1
		}, 5*time.Second, time.Millisecond)
		require.Zero(t, server.commits.Load())
	})
}

func TestRollbackFailureLog(t *testing.T) {
	for name, test := range map[string]struct {
		failure error
		logged  int
	}{
		"driver failure":            {failure: errors.New("connection lost"), logged: 1},
		"ended by the timeout":      {failure: context.DeadlineExceeded},
		"ended by the cancellation": {failure: context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			server := &fakeServer{
				finish: func() error { return test.failure },
			}
			db := sql.OpenDB(server)
			defer db.Close()
			logger := new(countingLogger)
			wrapper := sqltx.NewDefaultWrapper(db, logger, sqltx.WithDetachedTransactions(longTimeout))
			rejected := errors.New("rejected")
			require.Same(t, rejected, wrapper.WithTransaction(context.Background(), func(context.Context) error { return rejected }))
			require.Equal(t, test.logged, logger.warnings)
		})
	}
}

// The timeout does not reach Commit and Rollback: the call, its place and its
// connection wait until the driver gives up.
func TestWithDetachedTransactions_WaitsForDriverToFinish(t *testing.T) {
	networkTimeout := errors.New("network read timeout")
	rejected := errors.New("rejected")
	for name, test := range map[string]struct {
		callback func(context.Context) error
		check    func(*testing.T, error)
	}{
		"commit": {
			callback: func(context.Context) error { return nil },
			check: func(t *testing.T, err error) {
				require.ErrorIs(t, err, sqltx.ErrCommit)
				require.ErrorIs(t, err, networkTimeout)
			},
		},
		"rollback": {
			callback: func(context.Context) error { return rejected },
			check:    func(t *testing.T, err error) { require.Same(t, rejected, err) },
		},
		"rollback after timeout": {
			callback: func(ctx context.Context) error {
				<-ctx.Done()
				return ctx.Err()
			},
			check: func(t *testing.T, err error) { require.Equal(t, context.DeadlineExceeded, err) },
		},
	} {
		t.Run(name, func(t *testing.T) {
			finishing, giveUp := make(chan struct{}), make(chan struct{})
			server := &fakeServer{
				finish: func() error {
					close(finishing)
					<-giveUp
					return networkTimeout
				},
			}
			wrapper, db := newFakeWrapper(t, server,
				sqltx.WithMaxTransactions(1), sqltx.WithDetachedTransactions(shortTimeout))
			var expired <-chan struct{}
			result := make(chan error, 1)
			go func() {
				result <- wrapper.WithTransaction(context.Background(), func(ctx context.Context) error {
					expired = ctx.Done()
					return test.callback(ctx)
				})
			}()
			<-finishing
			<-expired

			ctx, cancel := context.WithTimeout(context.Background(), shortTimeout)
			defer cancel()
			require.ErrorIs(t, wrapper.WithTransaction(ctx, func(context.Context) error { return nil }), sqltx.ErrBegin)
			require.EqualValues(t, 1, server.begins.Load())
			require.Equal(t, 1, db.Stats().InUse)
			select {
			case err := <-result:
				t.Fatalf("returned before the driver: %v", err)
			default:
			}

			close(giveUp)
			test.check(t, <-result)
			require.Zero(t, db.Stats().InUse)
		})
	}
}

func TestWrapperOptions_RejectNonPositiveValues(t *testing.T) {
	for _, value := range []int{0, -1} {
		require.Panics(t, func() { sqltx.WithMaxTransactions(value) })
		require.Panics(t, func() { sqltx.WithDetachedTransactions(time.Duration(value)) })
	}
}

func unexpectedCallback(t *testing.T) func(context.Context) error {
	return func(context.Context) error {
		t.Error("callback ran for a caller that has left")
		return nil
	}
}

// waitingContext reports the first call of Done, when its caller starts to wait.
type waitingContext struct {
	context.Context
	once    sync.Once
	waiting chan struct{}
}

func (c *waitingContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.waiting) })
	return c.Context.Done()
}

type countingLogger struct{ warnings int }

func (l *countingLogger) Warn(string, ...any) { l.warnings++ }

func newFakeWrapper(t *testing.T, server *fakeServer, opts ...sqltx.WrapperOption) (*sqltx.DefaultWrapper, *sql.DB) {
	t.Helper()
	db := sql.OpenDB(server)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return sqltx.NewDefaultWrapper(db, noopLogger{}, opts...), db
}

func execute(ctx context.Context, wrapper *sqltx.DefaultWrapper) error {
	_, err := wrapper.Connection(ctx).ExecContext(ctx, "UPDATE test SET value = 1")
	return err
}

// fakeServer counts what its connections do. The optional functions decide how
// it answers.
type fakeServer struct {
	begin  func(context.Context) error
	exec   func(context.Context) error
	finish func() error

	begins, commits, rollbacks, closes atomic.Int64
}

func (s *fakeServer) Connect(context.Context) (driver.Conn, error) { return &fakeConn{server: s}, nil }
func (s *fakeServer) Driver() driver.Driver                        { return nil }

type fakeConn struct{ server *fakeServer }

func (c *fakeConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	c.server.begins.Add(1)
	if c.server.begin != nil {
		if err := c.server.begin(ctx); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func (c *fakeConn) ExecContext(ctx context.Context, _ string, _ []driver.NamedValue) (driver.Result, error) {
	return driver.RowsAffected(1), c.server.exec(ctx)
}

func (c *fakeConn) Commit() error {
	c.server.commits.Add(1)
	return c.server.end()
}

func (c *fakeConn) Rollback() error {
	c.server.rollbacks.Add(1)
	return c.server.end()
}

func (c *fakeConn) Close() error {
	c.server.closes.Add(1)
	return nil
}

func (*fakeConn) Begin() (driver.Tx, error)           { panic("use BeginTx") }
func (*fakeConn) Prepare(string) (driver.Stmt, error) { panic("unexpected Prepare") }

func (s *fakeServer) end() error {
	if s.finish == nil {
		return nil
	}
	return s.finish()
}
