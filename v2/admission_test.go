package rpc2

import (
	"context"
	"net"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// startServerWithOpts поднимает тестовый сервер с произвольными опциями.
func startServerWithOpts(t *testing.T, ctx context.Context, port int, opts ...ServerOption) *CustomRpcServer {
	t.Helper()
	base := []ServerOption{ServerWithAddress("127.0.0.1"), ServerWithPort(port)}
	svr := NewRpcServer(append(base, opts...)...)
	require.NoError(t, svr.RegisterName("TestServer", new(Server)))
	go func() { _ = svr.Accept(ctx) }()

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
			return svr
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("server did not start in time")
	return nil
}

func newTestClient(port int) *CustomRpcClient {
	return NewRpcClient(
		ClientWithAddress("127.0.0.1"),
		ClientWithPort(port),
	)
}

func TestServerRejectsWhenInflightExceeded(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := startServerWithOpts(t, ctx, 12370,
		ServerWithMaxInflight(1),
		ServerWithQueueTimeout(50*time.Millisecond),
	)

	slow := newTestClient(12370)
	defer func() { _ = slow.Close() }()

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var msg string
		_ = slow.Call(ctx, "TestServer.Sleep", 500*time.Millisecond, &msg)
	}()

	time.Sleep(100 * time.Millisecond)

	fast := newTestClient(12370)
	defer func() { _ = fast.Close() }()
	var msg string
	err := fast.Call(ctx, "TestServer.Hello", "busy", &msg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "too many in-flight requests")

	wg.Wait()

	st := srv.Stats()
	require.EqualValues(t, 1, st.Rejected)
	require.EqualValues(t, 1, st.Requests)
}

func TestServerRequestTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := startServerWithOpts(t, ctx, 12371,
		ServerWithRequestTimeout(50*time.Millisecond),
	)

	client := newTestClient(12371)
	defer func() { _ = client.Close() }()

	var msg string
	err := client.Call(ctx, "TestServer.Sleep", 5*time.Second, &msg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "context deadline exceeded")
	require.EqualValues(t, 1, srv.Stats().Timeouts)
}

func TestServerStatsCounters(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := startServerWithOpts(t, ctx, 12372, ServerWithMaxInflight(4))

	client := newTestClient(12372)
	defer func() { _ = client.Close() }()

	for i := 0; i < 3; i++ {
		var msg string
		require.NoError(t, client.Call(ctx, "TestServer.Hello", "x", &msg))
	}

	var msg string
	require.Error(t, client.Call(ctx, "TestServer.NoSuchMethod", "x", &msg))

	// Неизвестный метод отбивается ещё на чтении заголовка, до admission,
	// поэтому в Requests попадают только три валидных вызова.
	st := srv.Stats()
	require.EqualValues(t, 3, st.Requests)
	require.EqualValues(t, 0, st.Inflight)
}

func TestServerObserverSeesCalls(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var mu sync.Mutex
	var methods []string
	obs := observerFunc(func(method string, _, _ time.Duration, _ error) {
		mu.Lock()
		methods = append(methods, method)
		mu.Unlock()
	})

	startServerWithOpts(t, ctx, 12373, ServerWithObserver(obs))

	client := newTestClient(12373)
	defer func() { _ = client.Close() }()

	var msg string
	require.NoError(t, client.Call(ctx, "TestServer.Hello", "x", &msg))

	mu.Lock()
	defer mu.Unlock()
	require.Contains(t, methods, "TestServer.Hello")
}

type observerFunc func(method string, wait, duration time.Duration, err error)

func (f observerFunc) OnRequest(method string, wait, duration time.Duration, err error) {
	f(method, wait, duration, err)
}
