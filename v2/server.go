// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2025-2026 Mikhail Kantur

package rpc2

import (
	"bufio"
	"context"
	"errors"
	"go.slink.ws/logging"
	"go.slink.ws/rpc"
	"go.slink.ws/rpc2/v2/codec"
	"net"
	"strconv"
	"sync/atomic"
	"time"
)

const (
	tcp            = "tcp"
	remoteIpHeader = "CLIENT-IP-ADDRESS"
)

type CustomRpcServer struct {
	address   string
	port      int
	cryptoKey []byte
	svr       *rpc.Server
	handler   ServerHandler
	logger    logging.Logger

	// admission-контроль (см. admission) и его статистика
	maxInflight    int
	queueTimeout   time.Duration
	requestTimeout time.Duration
	observer       RequestObserver
	limiter        chan struct{}
	stats          ServerStats
}

// ServerStats — счётчики RPC-сервера для метрик.
type ServerStats struct {
	Inflight int32 // сейчас исполняется
	Waiting  int32 // ждут слот в очереди
	Rejected int32 // отказы ErrServerBusy
	Requests int32 // принятые к исполнению
	Errors   int32 // ошибки исполнения
	Timeouts int32 // сработал RequestTimeout
}

// RequestObserver получает результат обработки запроса. Реализация должна
// быть быстрой и потокобезопасной.
type RequestObserver interface {
	OnRequest(method string, wait, duration time.Duration, err error)
}

// Дефолты admission-контроля.
const (
	defaultMaxInflight  = 1024
	defaultQueueTimeout = 2 * time.Second
)

func NewRpcServer(opts ...ServerOption) *CustomRpcServer {
	svr := rpc.NewServer()
	server := &CustomRpcServer{
		logger:  logging.GetLogger("rpc-server"),
		port:    2233,
		address: "0.0.0.0",
		handler: NewBasicServerHandler(svr),
		svr:     svr,
	}
	// Middleware ставятся первыми: в цепочке rpc.Server они оказываются
	// снаружи пользовательских, поэтому лимит срабатывает до auth/трейсинга.
	svr.Use(server.admission)
	for _, opt := range opts {
		opt(server)
	}
	server.initAdmission()
	return server
}

// initAdmission применяет дефолты и создаёт семафор после разбора опций.
func (s *CustomRpcServer) initAdmission() {
	if s.maxInflight <= 0 {
		s.maxInflight = defaultMaxInflight
	}
	if s.queueTimeout <= 0 {
		s.queueTimeout = defaultQueueTimeout
	}
	s.limiter = make(chan struct{}, s.maxInflight)
}

// Stats отдаёт снимок счётчиков сервера.
func (s *CustomRpcServer) Stats() ServerStats {
	return ServerStats{
		Inflight: atomic.LoadInt32(&s.stats.Inflight),
		Waiting:  atomic.LoadInt32(&s.stats.Waiting),
		Rejected: atomic.LoadInt32(&s.stats.Rejected),
		Requests: atomic.LoadInt32(&s.stats.Requests),
		Errors:   atomic.LoadInt32(&s.stats.Errors),
		Timeouts: atomic.LoadInt32(&s.stats.Timeouts),
	}
}

// admission ограничивает число одновременно исполняемых запросов: запрос
// ждёт слот не дольше QueueTimeout, иначе получает ErrServerBusy; исполнение
// ограничено RequestTimeout (0 — без таймаута).
func (s *CustomRpcServer) admission(next rpc.MiddlewareHandler) rpc.MiddlewareHandler {
	return func(ctx context.Context, w rpc.ResponseWriter, req *rpc.Request) {
		start := time.Now()
		method := req.ServiceMethod

		atomic.AddInt32(&s.stats.Waiting, 1)
		timer := time.NewTimer(s.queueTimeout)
		select {
		case s.limiter <- struct{}{}:
			timer.Stop()
			atomic.AddInt32(&s.stats.Waiting, -1)
		case <-timer.C:
			atomic.AddInt32(&s.stats.Waiting, -1)
			atomic.AddInt32(&s.stats.Rejected, 1)
			w.WriteError(ErrServerBusy)
			s.observe(method, time.Since(start), time.Since(start), ErrServerBusy)
			return
		case <-ctx.Done():
			atomic.AddInt32(&s.stats.Waiting, -1)
			atomic.AddInt32(&s.stats.Rejected, 1)
			w.WriteError(ctx.Err())
			s.observe(method, time.Since(start), time.Since(start), ctx.Err())
			return
		}

		wait := time.Since(start)
		atomic.AddInt32(&s.stats.Inflight, 1)
		atomic.AddInt32(&s.stats.Requests, 1)
		defer func() {
			<-s.limiter
			atomic.AddInt32(&s.stats.Inflight, -1)
		}()

		if s.requestTimeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, s.requestTimeout)
			defer cancel()
		}

		// Response после next() уже возвращён в пул и переиспользован другим
		// запросом, поэтому w.Err() читать нельзя. Ошибки middleware ловим
		// обёрткой, таймаут определяем по собственному контексту.
		cw := &capturingWriter{inner: w}
		next(ctx, cw, req)

		err := cw.err
		if err == nil && s.requestTimeout > 0 && errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = context.DeadlineExceeded
		}
		if err != nil {
			atomic.AddInt32(&s.stats.Errors, 1)
			if errors.Is(err, context.DeadlineExceeded) {
				atomic.AddInt32(&s.stats.Timeouts, 1)
			}
		}
		s.observe(method, wait, time.Since(start), err)
	}
}

// capturingWriter запоминает ошибку, записанную middleware, не обращаясь к
// Response после возврата из цепочки (он уже в пуле).
type capturingWriter struct {
	inner rpc.ResponseWriter
	err   error
}

func (w *capturingWriter) Header() rpc.Header { return w.inner.Header() }

func (w *capturingWriter) WriteError(err error) {
	if err != nil && w.err == nil {
		w.err = err
	}
	w.inner.WriteError(err)
}

func (w *capturingWriter) Err() error { return w.err }

func (s *CustomRpcServer) observe(method string, wait, duration time.Duration, err error) {
	if s.observer != nil {
		s.observer.OnRequest(method, wait, duration, err)
	}
}

func (s *CustomRpcServer) Accept(ctx context.Context) error {
	addr := net.JoinHostPort(s.address, strconv.Itoa(s.port))
	addy, err := net.ResolveTCPAddr(tcp, addr)
	if err != nil {
		return err
	}
	listener, err := net.ListenTCP(tcp, addy)
	if err != nil {
		return err
	}
	s.logger.Info("rpc server listening on %s", addr)

	go func() {
		<-ctx.Done()
		_ = listener.Close()
	}()

	for {
		conn, err := listener.AcceptTCP()
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return ctx.Err()
			}
			s.logger.Error("rpc.Accept: failed to accept client connection: %s", err)
			continue
		}
		_ = conn.SetKeepAlive(true)
		_ = conn.SetNoDelay(true)
		go s.ServeConn(ctx, conn)
	}
}

func (s *CustomRpcServer) ServeConn(ctx context.Context, conn net.Conn) {
	defer func() {
		if r := recover(); r != nil {
			s.logger.Error("rpc: panic serving connection from %s: %v", conn.RemoteAddr(), r)
		}
		_ = conn.Close()
	}()

	cdc, err := codec.NewServerCodec(bufio.NewWriter(conn), conn, s.cryptoKey)
	if err != nil {
		s.logger.Error("rpc: create server codec: %s", err)
		return
	}
	defer func() { _ = cdc.Close() }()

	cctx := ctx
	if addr, ok := conn.RemoteAddr().(*net.TCPAddr); ok {
		cctx = context.WithValue(ctx, remoteIpHeader, addr.IP.String())
	}
	s.handler.Handle(cctx, cdc)
}

func (s *CustomRpcServer) RegisterName(name string, service any) error {
	return s.svr.RegisterName(name, service)
}
