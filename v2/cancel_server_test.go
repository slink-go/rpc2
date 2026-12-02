package rpc2

import (
	"context"
	"time"
)

// Sleep блокирует вызов до истечения d или отмены контекста. Нужен проверкам
// того, что отмена клиентского контекста не уничтожает соединение.
func (Server) Sleep(ctx context.Context, d time.Duration, msg *string) error {
	select {
	case <-time.After(d):
		*msg = "slept"
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
