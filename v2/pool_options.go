package rpc2

import (
	"fmt"
	"time"
)

// PoolOptions — настройки опционального пула соединений (arch §11.2).
// Дефолты — конфигурация, не API-константы.
type PoolOptions struct {
	// MaxConns — максимум одновременных соединений (bounded semaphore).
	MaxConns int
	// MaxIdleConns — максимум простаивающих соединений, возвращаемых в пул.
	MaxIdleConns int
	// MaxConnLifetime — максимальное время жизни соединения.
	MaxConnLifetime time.Duration
	// MaxIdleTime — максимальное время простоя до закрытия.
	MaxIdleTime time.Duration
	// DialTimeout — таймаут установления TCP-соединения.
	DialTimeout time.Duration
	// DialBackoff — начальная пауза перед повторным dial после сетевой
	// ошибки; в пределах окна вызовы получают ErrDialBackoff сразу.
	DialBackoff time.Duration
	// DialBackoffMax — верхняя граница паузы backoff'а.
	DialBackoffMax time.Duration
	// Observer — необязательный приёмник метрик по вызовам.
	Observer CallObserver
	// Middlewares — клиентские middleware, применяемые к контексту вызова
	// (авторизация, трейсинг). Тот же тип, что у ClientWithMiddleware.
	Middlewares []ClientContextMiddleware
	// Retries — сколько раз повторить вызов при сетевой ошибке (0 — не повторять).
	// Call повторяет только заведомо не отправленные вызовы (rpc.ErrShutdown),
	// CallRead — шире: любой сетевой обрыв, потому что чтение идемпотентно.
	Retries int
}

// DefaultPoolOptions возвращает дефолтные значения (архитектурный стартовый
// набор: 32 соединения, 16 idle, 5m lifetime, 60s idle, 500ms dial).
func DefaultPoolOptions() PoolOptions {
	return PoolOptions{
		MaxConns:        32,
		MaxIdleConns:    16,
		MaxConnLifetime: 5 * time.Minute,
		MaxIdleTime:     60 * time.Second,
		DialTimeout:     500 * time.Millisecond,
		DialBackoff:     200 * time.Millisecond,
		DialBackoffMax:  5 * time.Second,
	}
}

// CallObserver получает результат каждого вызова пула (попытки, включая
// ретраи). Реализация должна быть быстрой и потокобезопасной: горячий путь.
type CallObserver interface {
	OnCall(method string, duration time.Duration, err error)
}

// Validate проверяет корректность опций, применяя дефолты для нулевых полей.
func (o PoolOptions) Validate() (PoolOptions, error) {
	d := DefaultPoolOptions()
	if o.MaxConns <= 0 {
		o.MaxConns = d.MaxConns
	}
	if o.MaxIdleConns <= 0 {
		o.MaxIdleConns = d.MaxIdleConns
	}
	if o.MaxIdleConns > o.MaxConns {
		return o, fmt.Errorf("max idle (%d) must not exceed max conns (%d)", o.MaxIdleConns, o.MaxConns)
	}
	if o.MaxConnLifetime <= 0 {
		o.MaxConnLifetime = d.MaxConnLifetime
	}
	if o.MaxIdleTime <= 0 {
		o.MaxIdleTime = d.MaxIdleTime
	}
	if o.DialTimeout <= 0 {
		o.DialTimeout = d.DialTimeout
	}
	if o.DialBackoff <= 0 {
		o.DialBackoff = d.DialBackoff
	}
	if o.DialBackoffMax <= 0 {
		o.DialBackoffMax = d.DialBackoffMax
	}
	if o.DialBackoffMax < o.DialBackoff {
		o.DialBackoffMax = o.DialBackoff
	}
	return o, nil
}
