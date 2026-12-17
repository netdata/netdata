// SPDX-License-Identifier: GPL-3.0-or-later

package sqlpool

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const connectTimeout = time.Second

func TestOpenSingle_RecoversWhenServerStopsAnswering(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &fakeServer{}
		db := openSingle(t, server)

		server.silent.Store(true)
		connecting := ping(t, db, 5*time.Second)
		synctest.Wait()
		waiting := ping(t, db, time.Minute)
		synctest.Wait()
		require.EqualValues(t, 1, db.Stats().WaitCount)

		// The pool connects again for the waiting request.
		require.ErrorIs(t, <-connecting, context.DeadlineExceeded)
		synctest.Wait()
		require.EqualValues(t, 2, server.attempts.Load())

		server.silent.Store(false)
		require.ErrorIs(t, <-waiting, context.DeadlineExceeded)
		assert.NoError(t, <-ping(t, db, time.Minute))
	})
}

func TestOpenSingle_LimitsConnectionAttempts(t *testing.T) {
	tests := map[string]struct {
		requestTimeout time.Duration
		want           time.Duration
	}{
		"request without a deadline":     {want: connectTimeout},
		"request with a longer deadline": {requestTimeout: time.Minute, want: time.Minute},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				server := &fakeServer{}
				server.silent.Store(true)
				db := openSingle(t, server)
				start := time.Now()

				err := <-ping(t, db, test.requestTimeout)

				require.ErrorIs(t, err, context.DeadlineExceeded)
				assert.Equal(t, test.want, time.Since(start))
			})
		})
	}
}

func TestOpenSingle_ReusesConnectionUntilItsLifetimeEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &fakeServer{}
		db := openSingle(t, server)
		assert.Zero(t, server.attempts.Load())

		require.NoError(t, <-ping(t, db, 0))
		time.Sleep(connMaxLifetime - time.Second)
		require.NoError(t, <-ping(t, db, 0))
		assert.EqualValues(t, 1, server.attempts.Load())

		time.Sleep(2 * time.Second)
		require.NoError(t, <-ping(t, db, 0))
		assert.EqualValues(t, 2, server.attempts.Load())
	})
}

func openSingle(t *testing.T, server *fakeServer) *sql.DB {
	t.Helper()
	db := OpenSingle(server, connectTimeout)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	return db
}

// ping sends a request that needs a connection. A zero timeout means no deadline.
func ping(t *testing.T, db *sql.DB, timeout time.Duration) <-chan error {
	result := make(chan error, 1)
	go func() {
		ctx := t.Context()
		if timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
		result <- db.PingContext(ctx)
	}()
	return result
}

// fakeServer is a connector. A silent server accepts an attempt and does not answer.
type fakeServer struct {
	silent   atomic.Bool
	attempts atomic.Int32
}

func (s *fakeServer) Connect(ctx context.Context) (driver.Conn, error) {
	s.attempts.Add(1)
	if s.silent.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return fakeConn{}, nil
}

func (s *fakeServer) Driver() driver.Driver { return nil }

// fakeConn is a connection that only opens and closes.
type fakeConn struct{ driver.Conn }

func (fakeConn) Close() error { return nil }
