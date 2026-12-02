package rpc2

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"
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
