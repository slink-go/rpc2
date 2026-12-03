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
	"math/rand"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// PooledRpcClient — opt-in пул соединений для JRPC (arch §11.2, D-03).
// Существующий CustomRpcClient не изменяется: пул добавляется отдельно.
//
// Инвариант переиспользования: rpc.Client.Call возвращает nil при прикладных
// ошибках rpc2 (rs.Error/StatusApplicationError закодированы в body), и не-nil
// при ошибках транспорта, отмене контекста и серверных ошибках. Соединение
// повреждено только в первом случае:
//   - Call()==nil                         → соединение здорово, в idle-пул;
//   - отмена контекста или rpc.ServerError → соединение здорово, в idle-пул;
//   - прочие ошибки (net/io/EAGAIN/...)    → закрываем и НЕ возвращаем в пул.
type PooledRpcClient struct {
	address   string
	port      int
	cryptoKey []byte
	opts      PoolOptions
	logger    logging.Logger

	sem chan struct{}

	// idleSig закрывается при каждом возврате соединения в idle и тут же
	// заменяется новым каналом: так ожидающий acquire узнаёт, что появилось
	// готовое соединение, не дожидаясь idle-таймаута.
	idleSig chan struct{}

	// dialSem сериализует dial'ы, чтобы после падения бэкенда не открывать
	// лавину соединений; nextDial — момент, раньше которого dial не пробуем.
	dialSem      chan struct{}
	dialMu       sync.Mutex
	nextDial     time.Time
	dialFailures int
	lastDialErr  error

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
		dialSem:   make(chan struct{}, 1),
		idleSig:   make(chan struct{}),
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
		// Ретрай не должен упираться в окно dial-backoff'а: если бэкенд
		// недавно падал, ждём до конца окна, а не получаем ErrDialBackoff.
		wait := retryBackoff(attempt + 1)
		if cd := c.dialCooldown(); cd > wait {
			wait = cd
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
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

	started := time.Now()
	callErr := pc.rpcClient.Call(ctx, method, args, reply)
	// rpc.Client при отмене контекста шлёт __goRPC__.Cancel и возвращает
	// результат этого вызова (обычно nil), поэтому успешный ответ сверяем с
	// состоянием контекста: отменённый вызов не должен выглядеть успешным.
	if callErr == nil {
		if errCtx := ctx.Err(); errCtx != nil {
			callErr = errCtx
		}
	}
	if c.opts.Observer != nil {
		c.opts.Observer.OnCall(method, time.Since(started), callErr)
	}

	if callErr == nil || keepConnection(callErr) {
		c.release(pc)
		return callErr
	}

	// Соединение повреждено на уровне транспорта: закрываем, не возвращаем
	// в idle. Отмена контекста и серверные ошибки сюда не попадают.
	c.discard(pc)
	return callErr
}

// acquire берёт idle-соединение (с учётом eviction по времени) либо dial'ит
// под bounded semaphore. Семантически sem = число живых соединений: каждое
// соединение (idle или active) удерживает ровно один слот sem.
//
// Ждать приходится две разные вещи: разрешение открыть новое соединение
// (слот sem) и возврат уже открытого соединения в idle (idleSig). Без
// второго сигнала вызовы сверх MaxConns стояли до истечения idle-таймаута,
// хотя свободные соединения к этому моменту лежали в пуле.
func (c *PooledRpcClient) acquire(ctx context.Context) (*poolConn, error) {
	for {
		// 1. Idle-соединение отдаём сразу: его слот уже удерживается.
		// Сигнал берём до проверки idle, иначе возврат соединения между
		// проверкой и select остался бы незамеченным.
		sig := c.idleSignal()
		if pc := c.popIdle(); pc != nil {
			return pc, nil
		}
		if c.isClosed() {
			return nil, ErrPoolClosed
		}

		// 2. Ждём слот на новое соединение, возврат соединения в idle или
		// отмену.
		atomic.AddInt32(&c.waits, 1)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-sig:
			continue
		case c.sem <- struct{}{}:
		}

		// 3. Пока ждали слот, в idle могло появиться соединение: оно дешевле
		// нового dial, поэтому забираем его и возвращаем лишний слот.
		if pc := c.popIdle(); pc != nil {
			<-c.sem
			return pc, nil
		}
		if c.isClosed() {
			<-c.sem
			return nil, ErrPoolClosed
		}

		// 4. Dial под гейтом backoff'а. Успешное соединение удерживает слот sem.
		if err := c.beginDial(ctx); err != nil {
			<-c.sem
			return nil, err
		}
		atomic.AddInt32(&c.dials, 1)
		pc, err := c.dial(ctx)
		c.endDial(err)
		if err != nil {
			<-c.sem
			atomic.AddInt32(&c.errors, 1)
			return nil, err
		}
		atomic.AddInt32(&c.total, 1)
		atomic.AddInt32(&c.active, 1)
		return pc, nil
	}
}

// popIdle снимает здоровое idle-соединение; протухшие закрывает по пути и
// освобождает их слоты.
func (c *PooledRpcClient) popIdle() *poolConn {
	for {
		c.mu.Lock()
		if len(c.idle) == 0 {
			c.mu.Unlock()
			return nil
		}
		pc := c.idle[len(c.idle)-1]
		c.idle = c.idle[:len(c.idle)-1]
		c.mu.Unlock()
		if c.expired(pc) {
			c.destroy(pc, true)
			continue
		}
		atomic.AddInt32(&c.active, 1)
		return pc
	}
}

// idleSignal возвращает канал, который закрывается, когда соединение
// возвращается в idle; подписываться на него нужно до проверки idle.
func (c *PooledRpcClient) idleSignal() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.idleSig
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
		// Будим тех, кто ждёт именно соединение, а не разрешение на dial.
		close(c.idleSig)
		c.idleSig = make(chan struct{})
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()

	c.destroy(pc, true)
}

// destroy закрывает соединение и освобождает слот sem (discard=true —
// соединение уничтожено из-за ошибки или превышения лимитов).
//
// Освобождение слота не блокирующее: если учёт уже разъехался, зависший
// на пустом семафоре вызов подвесил бы воркер навсегда (destroy зовётся
// после возврата из RPC, вне контекста с дедлайном). Лучше временно
// превысить MaxConns и оставить след в логе, чем заклинить пул.
func (c *PooledRpcClient) destroy(pc *poolConn, discard bool) {
	_ = pc.close()
	if discard {
		atomic.AddInt32(&c.discards, 1)
	}
	select {
	case <-c.sem:
	default:
		c.logger.Warning("rpc2 pool %s:%d: semaphore accounting violated", c.address, c.port)
	}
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
	// Будим ожидающих: дальше они увидят закрытый пул и вернут ErrPoolClosed.
	close(c.idleSig)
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

// keepConnection сообщает, что соединение осталось рабочим: отмена контекста
// и серверные ошибки (rpc.ServerError) не ломают input loop rpc.Client.
func keepConnection(err error) bool {
	if err == nil {
		return true
	}
	var serverErr rpc.ServerError
	if errors.As(err, &serverErr) {
		return true
	}
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// ErrDialBackoff — бэкенд недавно не отвечал, повторный dial отложен.
var ErrDialBackoff = errors.New("rpc2 pool: dial backoff")

// beginDial занимает единственный слот dial'а и проверяет окно backoff'а.
// Успешный возврат означает, что слот занят и его нужно освободить endDial.
func (c *PooledRpcClient) beginDial(ctx context.Context) error {
	select {
	case c.dialSem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	c.dialMu.Lock()
	wait := time.Until(c.nextDial)
	last := c.lastDialErr
	c.dialMu.Unlock()
	if wait > 0 {
		<-c.dialSem
		if last != nil {
			return fmt.Errorf("%w (retry in %s): %v", ErrDialBackoff, wait.Round(time.Millisecond), last)
		}
		return ErrDialBackoff
	}
	return nil
}

// endDial освобождает слот dial'а и обновляет окно backoff'а: успех сбрасывает
// его, ошибка удваивает паузу до DialBackoffMax с джиттером ±20%.
func (c *PooledRpcClient) endDial(err error) {
	c.dialMu.Lock()
	if err == nil {
		c.dialFailures = 0
		c.lastDialErr = nil
		c.nextDial = time.Time{}
	} else {
		c.dialFailures++
		backoff := c.opts.DialBackoff
		for i := 1; i < c.dialFailures && backoff < c.opts.DialBackoffMax; i++ {
			backoff *= 2
		}
		if backoff > c.opts.DialBackoffMax {
			backoff = c.opts.DialBackoffMax
		}
		c.nextDial = time.Now().Add(jitter(backoff))
		c.lastDialErr = err
	}
	c.dialMu.Unlock()
	<-c.dialSem
}

// dialCooldown возвращает остаток окна backoff'а (0, если dial разрешён).
func (c *PooledRpcClient) dialCooldown() time.Duration {
	c.dialMu.Lock()
	defer c.dialMu.Unlock()
	if d := time.Until(c.nextDial); d > 0 {
		return d
	}
	return 0
}

// jitter разбрасывает паузу на ±20%, чтобы клиенты не били синхронно.
func jitter(d time.Duration) time.Duration {
	delta := float64(d) * 0.2
	return d + time.Duration((rand.Float64()*2-1)*delta)
}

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
	if errors.Is(err, ErrDialBackoff) {
		return true
	}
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
