package rpc2

import (
	"context"
	"errors"
	"io"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.slink.ws/rpc"
)

func TestPoolReusesConnectionOnSuccess(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startServer(t, ctx, 12350, nil)

	pool, err := NewPooledRpcClient("127.0.0.1", 12350, nil)
	requireNoErr(t, err)
	defer pool.Close()

	var msg string
	if err := pool.Call(ctx, "TestServer.Hello", "a", &msg); err != nil {
		t.Fatalf("call1: %v", err)
	}
	if msg != "Hello, a!" {
		t.Fatalf("msg=%q", msg)
	}
	if err := pool.Call(ctx, "TestServer.Hello", "b", &msg); err != nil {
		t.Fatalf("call2: %v", err)
	}

	// Второй вызов должен переиспользовать первое соединение: total==1.
	if s := pool.Stats(); s.Total != 1 {
		t.Fatalf("total = %d, want 1 (reuse)", s.Total)
	}
}

func TestPoolKeepsConnectionOnServerError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startServer(t, ctx, 12351, nil)

	pool, err := NewPooledRpcClient("127.0.0.1", 12351, nil)
	requireNoErr(t, err)
	defer pool.Close()

	// Несуществующий метод → rpc.ServerError. Это ответ сервера, соединение
	// остаётся рабочим: пул не должен его выбрасывать.
	var msg string
	if err := pool.Call(ctx, "TestServer.NoSuchMethod", "x", &msg); err == nil {
		t.Fatal("expected error for unknown method")
	}
	if s := pool.Stats(); s.Discards != 0 {
		t.Fatalf("discards = %d, want 0 (server error keeps connection)", s.Discards)
	}

	// Следующий вызов должен переиспользовать то же соединение (total==1).
	if err := pool.Call(ctx, "TestServer.Hello", "c", &msg); err != nil {
		t.Fatalf("call after server error: %v", err)
	}
	if s := pool.Stats(); s.Total != 1 {
		t.Fatalf("total = %d, want 1 (reuse after server error)", s.Total)
	}
}

func TestPoolCancelDoesNotDiscardConnection(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startServer(t, ctx, 12358, nil)

	pool, err := NewPooledRpcClient("127.0.0.1", 12358, nil, PoolOptions{
		MaxConns:     1,
		MaxIdleConns: 1,
	})
	requireNoErr(t, err)
	defer pool.Close()

	// Первый вызов блокируется на сервере и отменяется клиентом.
	callCtx, callCancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		var msg string
		done <- pool.Call(callCtx, "TestServer.Sleep", time.Minute, &msg)
	}()

	time.Sleep(50 * time.Millisecond)
	callCancel()
	if err := <-done; err == nil {
		t.Fatal("expected context cancellation")
	}

	if s := pool.Stats(); s.Discards != 0 {
		t.Fatalf("discards = %d, want 0 (cancellation keeps connection)", s.Discards)
	}

	// Соединение переиспользуется вторым вызовом.
	var msg string
	if err := pool.Call(ctx, "TestServer.Hello", "after-cancel", &msg); err != nil {
		t.Fatalf("call after cancel: %v", err)
	}
	if s := pool.Stats(); s.Total != 1 {
		t.Fatalf("total = %d, want 1 (reuse after cancellation)", s.Total)
	}
}

func TestPoolDialBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Порт, который никто не слушает.
	pool, err := NewPooledRpcClient("127.0.0.1", 1, nil, PoolOptions{
		MaxConns:       1,
		MaxIdleConns:   1,
		DialTimeout:    100 * time.Millisecond,
		DialBackoff:    5 * time.Second,
		DialBackoffMax: 5 * time.Second,
	})
	requireNoErr(t, err)
	defer pool.Close()

	var msg string
	if err := pool.Call(ctx, "TestServer.Hello", "a", &msg); err == nil {
		t.Fatal("expected dial error")
	}
	start := time.Now()
	err = pool.Call(ctx, "TestServer.Hello", "b", &msg)
	if err == nil {
		t.Fatal("expected backoff error")
	}
	if !errors.Is(err, ErrDialBackoff) {
		t.Fatalf("error = %v, want ErrDialBackoff", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("backoff call took %s, want fast fail", elapsed)
	}
	if s := pool.Stats(); s.Dials != 1 {
		t.Fatalf("dials = %d, want 1 (no dial inside backoff window)", s.Dials)
	}
}

func TestPoolConcurrent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startServer(t, ctx, 12352, nil)

	pool, err := NewPooledRpcClient("127.0.0.1", 12352, nil)
	requireNoErr(t, err)
	defer pool.Close()

	const n = 64
	var wg sync.WaitGroup
	errCh := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var msg string
			if err := pool.Call(ctx, "TestServer.Hello", strconv.Itoa(i), &msg); err != nil {
				errCh <- err
				return
			}
			if msg != "Hello, "+strconv.Itoa(i)+"!" {
				errCh <- errors.New("bad reply")
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent call: %v", err)
	}
	if s := pool.Stats(); s.Active != 0 {
		t.Fatalf("active after drain = %d, want 0", s.Active)
	}
}

func TestPoolCloseRejectsNewCalls(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startServer(t, ctx, 12353, nil)

	pool, err := NewPooledRpcClient("127.0.0.1", 12353, nil)
	requireNoErr(t, err)

	if err := pool.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	// idempotent
	if err := pool.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	var msg string
	if err := pool.Call(ctx, "TestServer.Hello", "x", &msg); !errors.Is(err, ErrPoolClosed) {
		t.Fatalf("call after close: %v, want ErrPoolClosed", err)
	}
}

func TestPoolDialConnectionRefused(t *testing.T) {
	// Порт с высокой вероятностью закрыт.
	pool, err := NewPooledRpcClient("127.0.0.1", 1, nil)
	requireNoErr(t, err)
	defer pool.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var msg string
	if err := pool.Call(ctx, "TestServer.Hello", "x", &msg); err == nil {
		t.Fatal("expected dial error for closed port")
	}
}

func requireNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// Пул без Retries: ошибка соединения возвращается сразу, без повторов.
func TestPoolNoRetryByDefault(t *testing.T) {
	t.Parallel()

	pool, err := NewPooledRpcClient("127.0.0.1", 1, nil) // порт 1 закрыт
	require.NoError(t, err)
	defer func() { _ = pool.Close() }()

	var msg string
	if err := pool.Call(context.Background(), "TestServer.Hello", "x", &msg); err == nil {
		t.Fatal("expected error on closed port")
	}
	if got := pool.Stats().Dials; got != 1 {
		t.Fatalf("dials = %d, want 1 (no retry by default)", got)
	}
}

// CallRead с Retries повторяет сетевую ошибку: попыток = Retries+1.
func TestPoolCallReadRetries(t *testing.T) {
	t.Parallel()

	pool, err := NewPooledRpcClient("127.0.0.1", 1, nil, PoolOptions{Retries: 2})
	require.NoError(t, err)
	defer func() { _ = pool.Close() }()

	var msg string
	if err := pool.CallRead(context.Background(), "TestServer.Hello", "x", &msg); err == nil {
		t.Fatal("expected error on closed port")
	}
	if got := pool.Stats().Dials; got != 3 {
		t.Fatalf("dials = %d, want 3 (1 attempt + 2 retries)", got)
	}
}

// Call не повторяет ошибку доставки: соединение не установилось, но и не
// «мертво» с точки зрения rpc.Client — повтор не гарантированно безопасен.
func TestPoolCallDoesNotRetryDialError(t *testing.T) {
	t.Parallel()

	pool, err := NewPooledRpcClient("127.0.0.1", 1, nil, PoolOptions{Retries: 3})
	require.NoError(t, err)
	defer func() { _ = pool.Close() }()

	var msg string
	if err := pool.Call(context.Background(), "TestServer.Hello", "x", &msg); err == nil {
		t.Fatal("expected error on closed port")
	}
	if got := pool.Stats().Dials; got != 1 {
		t.Fatalf("dials = %d, want 1", got)
	}
}

func TestRetryPredicates(t *testing.T) {
	t.Parallel()

	if !notSent(rpc.ErrShutdown) {
		t.Fatal("notSent должен считать rpc.ErrShutdown безопасным для повтора")
	}
	if notSent(errors.New("boom")) {
		t.Fatal("notSent не должен реагировать на произвольную ошибку")
	}
	if !isRetryable(rpc.ErrShutdown) {
		t.Fatal("isRetryable должен ретраить rpc.ErrShutdown")
	}
	if !isRetryable(io.EOF) {
		t.Fatal("isRetryable должен ретраить io.EOF")
	}
	if isRetryable(rpc.ServerError("business")) {
		t.Fatal("серверная ошибка не должна ретраиться")
	}
}

// Клиентские middleware применяются к контексту каждого вызова.
func TestPoolAppliesMiddlewares(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startServer(t, ctx, 12360, nil)

	var calls int32
	mw := func(c context.Context) context.Context {
		atomic.AddInt32(&calls, 1)
		return c
	}

	pool, err := NewPooledRpcClient("127.0.0.1", 12360, nil, PoolOptions{
		MaxConns:     1,
		MaxIdleConns: 1,
		Middlewares:  []ClientContextMiddleware{mw},
	})
	require.NoError(t, err)
	defer func() { _ = pool.Close() }()

	var msg string
	require.NoError(t, pool.Call(context.Background(), "TestServer.Hello", "x", &msg))
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("middleware calls = %d, want 1", got)
	}
}

// TestPoolExpiredIdleKeepsSlotAccounting churns a tiny pool whose idle
// connections expire almost immediately. Every call must finish inside its own
// deadline and the semaphore must keep exactly one slot per live connection:
// otherwise destroy blocks on an empty semaphore and the whole pool freezes.
func TestPoolExpiredIdleKeepsSlotAccounting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startServer(t, ctx, 12358, nil)

	pool, err := NewPooledRpcClient("127.0.0.1", 12358, nil, PoolOptions{
		MaxConns:     4,
		MaxIdleConns: 4,
		MaxIdleTime:  2 * time.Millisecond,
	})
	requireNoErr(t, err)
	defer pool.Close()

	const workers, perWorker = 8, 100
	var wg sync.WaitGroup
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < perWorker; j++ {
				cctx, ccancel := context.WithTimeout(ctx, 15*time.Second)
				var msg string
				err := pool.Call(cctx, "TestServer.Hello", "x", &msg)
				ccancel()
				if err != nil {
					t.Errorf("call %d: %v", j, err)
					return
				}
				time.Sleep(2 * time.Millisecond)
			}
		}()
	}
	wg.Wait()

	pool.mu.Lock()
	idle := len(pool.idle)
	active := int(atomic.LoadInt32(&pool.active))
	pool.mu.Unlock()
	if got := len(pool.sem); got != idle+active {
		t.Fatalf("semaphore holds %d slots, live connections = %d (idle %d + active %d)",
			got, idle+active, idle, active)
	}
}

// TestPoolWaitersReuseReturnedConnections checks that callers above MaxConns
// get a connection as soon as one is returned to the idle pool: they used to
// wait on the dial semaphore until an idle connection expired, so a burst of
// near-identical calls sat for the whole idle timeout with free connections.
func TestPoolWaitersReuseReturnedConnections(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startServer(t, ctx, 12359, nil)

	pool, err := NewPooledRpcClient("127.0.0.1", 12359, nil, PoolOptions{
		MaxConns:     2,
		MaxIdleConns: 2,
		MaxIdleTime:  time.Minute,
	})
	requireNoErr(t, err)
	defer pool.Close()

	const callers = 20
	var wg sync.WaitGroup
	errCh := make(chan error, callers)
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			cctx, ccancel := context.WithTimeout(ctx, 5*time.Second)
			defer ccancel()
			var msg string
			if err := pool.Call(cctx, "TestServer.Hello", strconv.Itoa(i), &msg); err != nil {
				errCh <- err
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("caller starved: %v", err)
	}
}
