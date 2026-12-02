// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2025-2026 Mikhail Kantur

package rpc2

import (
	"context"
	"time"

	"go.slink.ws/logging"
)

type ClientOption func(*CustomRpcClient)

func ClientWithCryptoKey(value []byte) ClientOption {
	return func(s *CustomRpcClient) {
		s.cryptoKey = value
	}
}

func ClientWithAddress(value string) ClientOption {
	return func(s *CustomRpcClient) {
		s.address = value
	}
}

func ClientWithPort(value int) ClientOption {
	return func(s *CustomRpcClient) {
		s.port = value
	}
}

func ClientWithLogger(value logging.Logger) ClientOption {
	return func(s *CustomRpcClient) {
		s.logger = value
	}
}

// ClientWithDialTimeout задаёт таймаут установления TCP-соединения.
// Нулевое значение оставляет дефолт (5s).
func ClientWithDialTimeout(value time.Duration) ClientOption {
	return func(c *CustomRpcClient) {
		c.dialTimeout = value
	}
}

type ClientContextMiddleware func(context.Context) context.Context

func ClientWithMiddleware(function ClientContextMiddleware) ClientOption {
	return func(c *CustomRpcClient) {
		c.middlewares = append(c.middlewares, function)
	}
}
