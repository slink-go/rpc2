package rpc2

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// startServer поднимает тестовый сервер на порту и ждёт, пока он начнёт
// принимать соединения. Используется тестами пула.
func startServer(t *testing.T, ctx context.Context, port int, cryptoKey []byte) {
	svr := NewRpcServer(
		ServerWithAddress("127.0.0.1"),
		ServerWithPort(port),
		ServerWithCryptoKey(cryptoKey),
	)
	require.NoError(t, svr.RegisterName("TestServer", new(Server)))
	go func() { _ = svr.Accept(ctx) }()

	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		conn, err := net.Dial("tcp", addr)
		if err == nil {
			_ = conn.Close()
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("server did not start in time")
}
