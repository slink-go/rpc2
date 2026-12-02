// SPDX-License-Identifier: AGPL-3.0-only
// Copyright (C) 2025-2026 Mikhail Kantur

package rpc2

import (
	"time"

	"go.slink.ws/logging"
	"go.slink.ws/rpc"
)

type ServerOption func(*CustomRpcServer)

func ServerWithCryptoKey(value []byte) ServerOption {
	return func(s *CustomRpcServer) {
		s.cryptoKey = value
	}
}

func ServerWithAddress(value string) ServerOption {
	return func(s *CustomRpcServer) {
		s.address = value
	}
}

func ServerWithPort(value int) ServerOption {
	return func(s *CustomRpcServer) {
		s.port = value
	}
}

func ServerWithHandler(value ServerHandler) ServerOption {
	return func(s *CustomRpcServer) {
		s.handler = value
	}
}

func ServerWithLogger(value logging.Logger) ServerOption {
	return func(s *CustomRpcServer) {
		s.logger = value
	}
}

func ServerWithMiddleware(value rpc.MiddlewareFunc) ServerOption {
	return func(s *CustomRpcServer) {
		s.svr.Use(value)
	}
}

// ServerWithMaxInflight ограничивает число одновременно исполняемых запросов
// (дефолт 1024). При переполнении запрос ждёт слот не дольше QueueTimeout.
func ServerWithMaxInflight(value int) ServerOption {
	return func(s *CustomRpcServer) {
		s.maxInflight = value
	}
}

// ServerWithQueueTimeout задаёт, сколько запрос может ждать свободный слот
// перед ErrServerBusy (дефолт 2s).
func ServerWithQueueTimeout(value time.Duration) ServerOption {
	return func(s *CustomRpcServer) {
		s.queueTimeout = value
	}
}

// ServerWithRequestTimeout ограничивает время исполнения запроса; 0 (дефолт)
// означает «без таймаута».
func ServerWithRequestTimeout(value time.Duration) ServerOption {
	return func(s *CustomRpcServer) {
		s.requestTimeout = value
	}
}

// ServerWithObserver подключает приёмник метрик по запросам.
func ServerWithObserver(value RequestObserver) ServerOption {
	return func(s *CustomRpcServer) {
		s.observer = value
	}
}
