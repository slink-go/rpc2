package rpc2

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"go.slink.ws/logging"
	"go.slink.ws/rpc"
	"go.slink.ws/rpc2/v2/codec"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// PooledRpcClient — opt-in пул соединений для JRPC (arch §11.2, D-03).
// Существующий CustomRpcClient не изменяется: пул добавляется отдельно.
//
// Инвариант переиспользования (codemem #341): rpc.Client.Call возвращает nil
// при прикладных ошибках rpc2 (rs.Error/StatusApplicationError закодированы в
// body и декодируются в reply), но возвращает не-nil при wire/protocol-ошибках,
// включая rpc.ServerError, который ломает input loop и соединение. Поэтому:
//   - Call()==nil  → соединение здорово, возвращаем в idle-пул;
//   - Call()!=nil  → соединение повреждено, закрываем и НЕ возвращаем в пул.
type PooledRpcClient struct {
	address   string
	port      int
	cryptoKey []byte
	opts      PoolOptions
	logger    logging.Logger

	sem chan struct{}

	mu       sync.Mutex
	idle     []*poolConn
	closed   bool
	total    int32
	active   int32
	waits    int32
	dials    int32
	errors   int32
	discards int32
}

// poolConn — одно соединение с уже созданным rpc.Client.
type poolConn struct {
	conn      net.Conn
	rpcClient *rpc.Client
	createdAt time.Time
	lastUsed  time.Time
}

// PoolStats — snapshot счётчиков пула для метрик (arch §19.1).
type PoolStats struct {
	Idle     int32
	Active   int32
	Total    int32
	Waits    int32
	Dials    int32
	Errors   int32
	Discards int32
}

// NewPooledRpcClient создаёт пул. address/port/cryptoKey соответствуют
// CustomRpcClient; opts применяются с дефолтами.
func NewPooledRpcClient(address string, port int, cryptoKey []byte, opts ...PoolOptions) (*PooledRpcClient, error) {
	if address == "" {
		return nil, fmt.Errorf("rpc2 pool: empty address")
	}
	var o PoolOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	valid, err := o.Validate()
	if err != nil {
		return nil, fmt.Errorf("rpc2 pool: %w", err)
	}
	return &PooledRpcClient{
		address:   address,
		port:      port,
		cryptoKey: cryptoKey,
		opts:      valid,
		logger:    logging.GetLogger("rpc2-pool"),
		sem:       make(chan struct{}, valid.MaxConns),
	}, nil
}

// Call выполняет RPC через пул.
//
// Если в PoolOptions заданы Retries, вызов повторяется только тогда, когда
// запрос заведомо не ушёл в сеть (rpc.ErrShutdown): повтор такого вызова
// безопасен и для write-методов. Прочие ошибки возвращаются сразу — запрос
// мог быть доставлен.
func (c *PooledRpcClient) Call(ctx context.Context, method string, args interface{}, reply interface{}) error {
	return c.callWithRetry(ctx, method, args, reply, notSent)
}

// CallRead — вызов идемпотентного чтения: допускает более широкий набор
// сетевых ошибок (обрыв, EOF), потому что повтор чтения безопасен.
func (c *PooledRpcClient) CallRead(ctx context.Context, method string, args interface{}, reply interface{}) error {
	return c.callWithRetry(ctx, method, args, reply, isRetryable)
}

func (c *PooledRpcClient) callWithRetry(ctx context.Context, method string, args interface{}, reply interface{}, retryable func(error) bool) error {
	for attempt := 0; ; attempt++ {
		err := c.callOnce(ctx, method, args, reply)
		if err == nil {
			return nil
		}
		if attempt >= c.opts.Retries || !retryable(err) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(retryBackoff(attempt + 1)):
		}
	}
}

// callOnce — один вызов на одном соединении. После возврата проверяет
// состояние соединения и либо возвращает его в пул, либо уничтожает.
func (c *PooledRpcClient) callOnce(ctx context.Context, method string, args interface{}, reply interface{}) error {
	pc, err := c.acquire(ctx)
	if err != nil {
		return err
	}

	// Клиентские middleware (авторизация, трейсинг) применяются к контексту
	// вызова так же, как в CustomRpcClient.Call.
	for _, mw := range c.opts.Middlewares {
		ctx = mw(ctx)
	}
	if err := ctx.Err(); err != nil {
		c.release(pc)
		return err
	}

	callErr := pc.rpcClient.Call(ctx, method, args, reply)

	if callErr == nil {
		c.release(pc)
		return nil
	}

	// Соединение повреждено (protocol/context/ServerError): закрываем, не
	// возвращаем в idle.
	c.discard(pc)
	return callErr
}

// acquire берёт idle-соединение (с учётом eviction по времени) либо dial'ит
// под bounded semaphore. Семантически sem = число живых соединений: каждое
// соединение (idle или active) удерживает ровно один слот sem.
func (c *PooledRpcClient) acquire(ctx context.Context) (*poolConn, error) {
	// 1. Пытаемся взять idle-соединение без блокировки semaphore (его слот
	// уже удерживается — просто перемещаем idle→active).
	c.mu.Lock()
	for len(c.idle) > 0 {
		pc := c.idle[len(c.idle)-1]
		c.idle = c.idle[:len(c.idle)-1]
		if c.expired(pc) {
			c.mu.Unlock()
			c.destroy(pc, true)
			c.mu.Lock()
			continue
		}
		c.mu.Unlock()
		atomic.AddInt32(&c.active, 1)
		return pc, nil
	}
	c.mu.Unlock()

	// 2. Семафор ограничивает максимум одновременных соединений.
	atomic.AddInt32(&c.waits, 1)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case c.sem <- struct{}{}:
	}

	// После получения слота ещё раз проверяем idle (кто-то мог вернуть).
	// Idle-соединение само удерживает слот, поэтому отдаём только что взятый.
	c.mu.Lock()
	if len(c.idle) > 0 {
		pc := c.idle[len(c.idle)-1]
		c.idle = c.idle[:len(c.idle)-1]
		c.mu.Unlock()
		<-c.sem
		if c.expired(pc) {
			c.destroy(pc, true)
		} else {
			atomic.AddInt32(&c.active, 1)
			return pc, nil
		}
		// fallthrough to dial (переиспользуем ранее взятый слот)
	} else {
		c.mu.Unlock()
	}

	if c.isClosed() {
		<-c.sem
		return nil, ErrPoolClosed
	}

	// 3. Dial. Успешное соединение удерживает слот sem.
	atomic.AddInt32(&c.dials, 1)
	pc, err := c.dial(ctx)
	if err != nil {
		<-c.sem
		atomic.AddInt32(&c.errors, 1)
		return nil, err
	}
	atomic.AddInt32(&c.total, 1)
	atomic.AddInt32(&c.active, 1)
	return pc, nil
}

// release возвращает здоровое соединение в idle-пул. Слот sem удерживается
// соединением дальше; освобождается только при уничтожении conn.
func (c *PooledRpcClient) release(pc *poolConn) {
	atomic.AddInt32(&c.active, -1)
	pc.lastUsed = time.Now()

	c.mu.Lock()
	closed := c.closed
	if !closed && len(c.idle) < c.opts.MaxIdleConns && !c.expired(pc) {
		c.idle = append(c.idle, pc)
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()

	c.destroy(pc, true)
}

// destroy закрывает соединение и освобождает слот sem (discard=true —
// соединение уничтожено из-за ошибки или превышения лимитов).
func (c *PooledRpcClient) destroy(pc *poolConn, discard bool) {
	_ = pc.close()
	if discard {
		atomic.AddInt32(&c.discards, 1)
	}
	<-c.sem
}

// discard закрывает повреждённое соединение и освобождает слот.
func (c *PooledRpcClient) discard(pc *poolConn) {
	atomic.AddInt32(&c.active, -1)
	atomic.AddInt32(&c.errors, 1)
	c.destroy(pc, true)
}

// dial устанавливает TCP-соединение и оборачивает его кодеком и rpc.Client.
func (c *PooledRpcClient) dial(ctx context.Context) (*poolConn, error) {
	d := net.Dialer{Timeout: c.opts.DialTimeout}
	conn, err := d.DialContext(ctx, "tcp", fmt.Sprintf("%s:%d", c.address, c.port))
	if err != nil {
		return nil, err
	}
	cc, err := codec.NewClientCodec(bufio.NewWriter(conn), conn, c.cryptoKey)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &poolConn{
		conn:      conn,
		rpcClient: rpc.NewClientWithCodec(cc),
		createdAt: time.Now(),
		lastUsed:  time.Now(),
	}, nil
}

func (c *PooledRpcClient) expired(pc *poolConn) bool {
	now := time.Now()
	if c.opts.MaxConnLifetime > 0 && now.Sub(pc.createdAt) > c.opts.MaxConnLifetime {
		return true
	}
	if c.opts.MaxIdleTime > 0 && now.Sub(pc.lastUsed) > c.opts.MaxIdleTime {
		return true
	}
	return false
}

func (c *PooledRpcClient) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// Stats возвращает snapshot счётчиков.
func (c *PooledRpcClient) Stats() PoolStats {
	return PoolStats{
		Idle:     int32(len(c.idle)),
		Active:   atomic.LoadInt32(&c.active),
		Total:    atomic.LoadInt32(&c.total),
		Waits:    atomic.LoadInt32(&c.waits),
		Dials:    atomic.LoadInt32(&c.dials),
		Errors:   atomic.LoadInt32(&c.errors),
		Discards: atomic.LoadInt32(&c.discards),
	}
}

// Close закрывает пул: запрещает новые acquire и закрывает idle-соединения.
// Активные вызовы завершаются, но новые acquire возвращают ErrPoolClosed.
func (c *PooledRpcClient) Close() error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	idle := c.idle
	c.idle = nil
	c.mu.Unlock()

	var firstErr error
	for _, pc := range idle {
		if err := pc.close(); err != nil && firstErr == nil {
			firstErr = err
		}
		<-c.sem
	}
	return firstErr
}

func (pc *poolConn) close() error {
	_ = pc.rpcClient.Close()
	return pc.conn.Close()
}

// ErrPoolClosed возвращается при acquire после Close.
var ErrPoolClosed = errors.New("rpc2 pool: closed")

// retryBackoff — пауза перед повтором: 50ms, 100ms, 200ms ... до 2s.
func retryBackoff(attempt int) time.Duration {
	d := 50 * (1 << attempt)
	if d > 2000 {
		d = 2000
	}
	return time.Duration(d) * time.Millisecond
}

// notSent сообщает, что запрос не ушёл в сеть: rpc.Client возвращает
// rpc.ErrShutdown из send(), когда соединение уже мертво. Повтор такого
// вызова не может задублировать запись.
func notSent(err error) bool {
	return errors.Is(err, rpc.ErrShutdown)
}

// isRetryable — расширенный набор ошибок для идемпотентных чтений:
// серверная бизнес-ошибка не ретраится, сетевые — ретраятся.
func isRetryable(err error) bool {
	if err == nil {
		return false
	}
	var se rpc.ServerError
	if errors.As(err, &se) {
		return false
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, rpc.ErrShutdown) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF)
}
