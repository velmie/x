package sqltx_test

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"math/rand"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/velmie/x/sqltx"
)

const testTimeout = 10 * time.Second

// The context ends while database/sql, not WithTransaction, has to roll back.
func TestWithMaxTransactions_WaitsForBackgroundRollback(t *testing.T) {
	for name, test := range map[string]struct {
		duringBegin bool
		plain       bool
	}{
		"during the callback": {},
		"during Begin":        {duringBegin: true},
		"driver that cannot validate a connection": {plain: true},
	} {
		test := test
		t.Run(name, func(t *testing.T) {
			ctx, leave := context.WithCancel(context.Background())
			defer leave()
			rollingBack, finishRollback := make(chan struct{}), make(chan struct{})
			var first sync.Once
			server := &fakeServer{plain: test.plain, rollback: func() error {
				first.Do(func() {
					close(rollingBack)
					<-finishRollback
				})
				return nil
			}}
			if test.duringBegin {
				server.begin = func(context.Context) error {
					leave()
					return nil
				}
			}
			wrapper, db := limitedWrapper(t, server, 1)

			left := make(chan error, 1)
			go func() {
				left <- wrapper.WithTransaction(ctx, func(ctx context.Context) error {
					leave()
					<-rollingBack
					return ctx.Err()
				})
			}()
			receive(t, rollingBack)
			next := make(chan error, 1)
			go func() { next <- wrapper.WithTransaction(context.Background(), succeed) }()

			select {
			case <-left:
				close(finishRollback)
				t.Fatal("WithTransaction returned before the rollback finished")
			case <-next:
				close(finishRollback)
				t.Fatal("another transaction ran before the rollback finished")
			case <-time.After(50 * time.Millisecond):
			}
			require.Equal(t, 1, db.Stats().InUse)
			close(finishRollback)
			require.ErrorIs(t, receive(t, left), context.Canceled)
			require.NoError(t, receive(t, next))
			require.EqualValues(t, 1, server.mostActive.Load())
		})
	}
}

func TestWithMaxTransactions_CancellationReachesCallback(t *testing.T) {
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	server := &fakeServer{exec: func(ctx context.Context) error {
		leave()
		<-ctx.Done()
		return ctx.Err()
	}}
	wrapper, _ := limitedWrapper(t, server, 1)
	err := wrapper.WithTransaction(ctx, func(ctx context.Context) error {
		_, err := wrapper.Connection(ctx).ExecContext(ctx, "UPDATE test SET value = 1")
		return err
	})
	require.Same(t, context.Canceled, err)
}

func TestWithMaxTransactions_CanceledBeforeCommit(t *testing.T) {
	ctx, leave := context.WithCancel(context.Background())
	defer leave()
	server := &fakeServer{}
	wrapper, _ := limitedWrapper(t, server, 1)
	err := wrapper.WithTransaction(ctx, func(context.Context) error {
		leave()
		return nil
	})
	require.ErrorIs(t, err, sqltx.ErrCommit)
	require.Zero(t, server.commits.Load())
	require.Zero(t, server.active.Load())
}

func TestWithMaxTransactions_CanceledWhileWaiting(t *testing.T) {
	t.Run("for a slot", func(t *testing.T) {
		server := &fakeServer{}
		wrapper, _ := limitedWrapper(t, server, 1)
		require.NoError(t, wrapper.WithTransaction(context.Background(), func(context.Context) error {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			err := wrapper.WithTransaction(ctx, unexpected(t))
			require.ErrorIs(t, err, sqltx.ErrBegin)
			require.ErrorIs(t, err, context.DeadlineExceeded)
			return nil
		}))
		require.EqualValues(t, 1, server.begins.Load())
	})
	t.Run("for a connection", func(t *testing.T) {
		wrapper, db := limitedWrapper(t, &fakeServer{}, 1)
		db.SetMaxOpenConns(1)
		conn, err := db.Conn(context.Background())
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		err = wrapper.WithTransaction(ctx, unexpected(t))
		require.ErrorIs(t, err, sqltx.ErrBegin)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, conn.Close())
		runNext(t, wrapper)
	})
	t.Run("for Begin", func(t *testing.T) {
		server := &fakeServer{begin: func(ctx context.Context) error {
			<-ctx.Done()
			return ctx.Err()
		}}
		wrapper, _ := limitedWrapper(t, server, 1)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		defer cancel()
		err := wrapper.WithTransaction(ctx, unexpected(t))
		require.ErrorIs(t, err, sqltx.ErrBegin)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		server.begin = nil
		runNext(t, wrapper)
	})
}

func TestWithMaxTransactions_NestedCallReusesSlot(t *testing.T) {
	server := &fakeServer{}
	wrapper, _ := limitedWrapper(t, server, 1)
	require.NoError(t, wrapper.WithTransaction(context.Background(), func(ctx context.Context) error {
		outer := wrapper.Connection(ctx)
		return wrapper.WithTransaction(ctx, func(ctx context.Context) error {
			require.Same(t, outer, wrapper.Connection(ctx))
			return nil
		})
	}))
	require.EqualValues(t, 1, server.begins.Load())
}

func TestWithMaxTransactions_FreesSlot(t *testing.T) {
	failure := errors.New("failed")
	for name, test := range map[string]struct {
		server   *fakeServer
		callback func(context.Context) error
	}{
		"callback error": {&fakeServer{}, func(context.Context) error { return failure }},
		"panic":          {&fakeServer{}, func(context.Context) error { panic("failed") }},
		"Goexit":         {&fakeServer{}, func(context.Context) error { runtime.Goexit(); return nil }},
		"commit error":   {&fakeServer{commit: once(failure)}, succeed},
		"rollback error": {&fakeServer{rollback: once(failure)}, func(context.Context) error { return failure }},
		"lost connection": {
			&fakeServer{rollback: once(driver.ErrBadConn)}, func(context.Context) error { return failure },
		},
		"begin error": {&fakeServer{begin: func(context.Context) error { return failure }}, unexpected(t)},
	} {
		test := test
		t.Run(name, func(t *testing.T) {
			wrapper, db := limitedWrapper(t, test.server, 1)
			done := make(chan struct{})
			go func() {
				defer close(done)
				_ = wrapper.WithTransaction(context.Background(), test.callback)
			}()
			receive(t, done)
			require.Zero(t, test.server.active.Load())
			require.Zero(t, db.Stats().InUse)
			test.server.begin = nil
			runNext(t, wrapper)
		})
	}
}

// All idle connections are dead, as after a restart of the database.
func TestWithMaxTransactions_ReplacesDeadConnections(t *testing.T) {
	const idle = 8
	server := &fakeServer{}
	wrapper, db := limitedWrapper(t, server, 1)
	db.SetMaxIdleConns(idle)
	var conns []*sql.Conn
	for i := 0; i < idle; i++ {
		conn, err := db.Conn(context.Background())
		require.NoError(t, err)
		conns = append(conns, conn)
	}
	for _, conn := range conns {
		require.NoError(t, conn.Close())
	}
	server.deadUpTo.Store(server.opened.Load())
	runNext(t, wrapper)

	server.begin = func(context.Context) error { return driver.ErrBadConn }
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	err := wrapper.WithTransaction(ctx, unexpected(t))
	require.ErrorIs(t, err, driver.ErrBadConn)
	server.begin = nil
	runNext(t, wrapper)
}

// The only connection dies while a transaction waits for it.
func TestWithMaxTransactions_ReplacesConnectionThatDiesWhileWaiting(t *testing.T) {
	server := &fakeServer{}
	wrapper, db := limitedWrapper(t, server, 1)
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- wrapper.WithTransaction(context.Background(), succeed) }()
	require.Eventually(t, func() bool { return db.Stats().WaitCount == 1 }, testTimeout, time.Millisecond)
	server.deadUpTo.Store(server.opened.Load())
	require.NoError(t, conn.Close())
	require.NoError(t, <-done)
}

func TestWithMaxTransactions_Stress(t *testing.T) {
	const (
		limit   = 3
		workers = 24
		rounds  = 200
	)
	before := runtime.NumGoroutine()
	pause := func() { time.Sleep(time.Duration(rand.Intn(200)) * time.Microsecond) }
	sometimes := func(err error) error {
		pause()
		if rand.Intn(10) == 0 {
			return err
		}
		return nil
	}
	server := &fakeServer{
		begin:    func(context.Context) error { return sometimes(driver.ErrBadConn) },
		commit:   func() error { return sometimes(driver.ErrBadConn) },
		rollback: func() error { return sometimes(driver.ErrBadConn) },
	}
	db := sql.OpenDB(server)
	db.SetMaxOpenConns(2 * limit)
	wrapper := sqltx.NewDefaultWrapper(db, noopLogger{}, sqltx.WithMaxTransactions(limit))
	var group sync.WaitGroup
	for i := 0; i < workers; i++ {
		group.Add(1)
		go func() {
			defer group.Done()
			for j := 0; j < rounds; j++ {
				ctx, cancel := context.WithTimeout(context.Background(), time.Duration(rand.Intn(1500))*time.Microsecond)
				_ = wrapper.WithTransaction(ctx, func(ctx context.Context) error {
					pause()
					switch rand.Intn(10) {
					case 0:
						panic("failed")
					case 1:
						return errors.New("failed")
					case 2:
						cancel()
					}
					return nil
				})
				cancel()
			}
		}()
	}
	group.Wait()
	require.EqualValues(t, limit, server.mostActive.Load(), "transactions at once")
	require.Zero(t, server.active.Load())
	require.NoError(t, db.Close())
	// Goroutines that database/sql started may still be on their way out.
	for deadline := time.Now().Add(testTimeout); runtime.NumGoroutine() > before; time.Sleep(time.Millisecond) {
		require.True(t, time.Now().Before(deadline), "%d goroutines leaked", runtime.NumGoroutine()-before)
	}
	require.Equal(t, server.opened.Load(), server.closed.Load(), "connections leaked")
}

func TestWithMaxTransactions_RejectsNonPositiveLimit(t *testing.T) {
	require.Panics(t, func() { sqltx.WithMaxTransactions(0) })
	require.Panics(t, func() { sqltx.WithMaxTransactions(-1) })
}

func limitedWrapper(t *testing.T, server *fakeServer, limit int) (*sqltx.DefaultWrapper, *sql.DB) {
	t.Helper()
	db := sql.OpenDB(server)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return sqltx.NewDefaultWrapper(db, noopLogger{}, sqltx.WithMaxTransactions(limit)), db
}

func succeed(context.Context) error { return nil }

func unexpected(t *testing.T) func(context.Context) error {
	return func(context.Context) error {
		t.Error("unexpected callback")
		return nil
	}
}

func once(err error) func() error {
	var called atomic.Bool
	return func() error {
		if called.Swap(true) {
			return nil
		}
		return err
	}
}

func runNext(t *testing.T, wrapper *sqltx.DefaultWrapper) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), testTimeout)
	defer cancel()
	require.NoError(t, wrapper.WithTransaction(ctx, succeed))
}

func receive[T any](t *testing.T, values <-chan T) (value T) {
	t.Helper()
	select {
	case value = <-values:
	case <-time.After(testTimeout):
		t.Fatal("timed out")
	}
	return value
}

// fakeServer counts the transactions that the driver has not finished. The
// optional functions decide how it answers.
type fakeServer struct {
	plain            bool // connections implement neither SessionResetter nor Validator
	begin, exec      func(context.Context) error
	commit, rollback func() error

	begins, commits, active, mostActive atomic.Int64
	opened, closed                      atomic.Int64
	deadUpTo                            atomic.Int64 // connections up to this number fail in Begin
}

func (s *fakeServer) Driver() driver.Driver { return nil }

func (s *fakeServer) Connect(context.Context) (driver.Conn, error) {
	conn := &fakeConn{server: s, number: s.opened.Add(1)}
	if s.plain {
		return conn, nil
	}
	return validatedConn{conn}, nil
}

type fakeConn struct {
	server *fakeServer
	number int64
}

func (c *fakeConn) BeginTx(ctx context.Context, _ driver.TxOptions) (driver.Tx, error) {
	s := c.server
	s.begins.Add(1)
	if c.number <= s.deadUpTo.Load() {
		return nil, driver.ErrBadConn
	}
	active := s.active.Add(1)
	for most := s.mostActive.Load(); active > most && !s.mostActive.CompareAndSwap(most, active); {
		most = s.mostActive.Load()
	}
	if s.begin != nil {
		if err := s.begin(ctx); err != nil {
			s.active.Add(-1)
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
	return c.end(c.server.commit)
}

func (c *fakeConn) Rollback() error { return c.end(c.server.rollback) }

func (c *fakeConn) end(answer func() error) error {
	defer c.server.active.Add(-1)
	if answer == nil {
		return nil
	}
	return answer()
}

func (c *fakeConn) Close() error {
	c.server.closed.Add(1)
	return nil
}

func (*fakeConn) Begin() (driver.Tx, error)           { panic("use BeginTx") }
func (*fakeConn) Prepare(string) (driver.Stmt, error) { panic("unexpected Prepare") }

// validatedConn makes database/sql keep the connection after a background rollback.
type validatedConn struct{ *fakeConn }

func (validatedConn) ResetSession(context.Context) error { return nil }
func (validatedConn) IsValid() bool                      { return true }
