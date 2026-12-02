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

func TestPoolEvictsOnWireError(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	startServer(t, ctx, 12351, nil)

	pool, err := NewPooledRpcClient("127.0.0.1", 12351, nil)
	requireNoErr(t, err)
	defer pool.Close()

	// Несуществующий метод → rpc.ServerError → соединение должно быть evict'нуто.
	var msg string
	if err := pool.Call(ctx, "TestServer.NoSuchMethod", "x", &msg); err == nil {
		t.Fatal("expected error for unknown method")
	}
	if s := pool.Stats(); s.Discards != 1 {
		t.Fatalf("discards = %d, want 1 (evict on wire error)", s.Discards)
	}

	// После evict следующий успешный вызов должен dial заново (total==2).
	if err := pool.Call(ctx, "TestServer.Hello", "c", &msg); err != nil {
		t.Fatalf("call after evict: %v", err)
	}
	if s := pool.Stats(); s.Total != 2 {
		t.Fatalf("total = %d, want 2 (re-dial after evict)", s.Total)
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
