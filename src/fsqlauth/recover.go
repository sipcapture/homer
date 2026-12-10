// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package fsqlauth

import (
	"context"
	"fmt"
	"runtime/debug"

	logger "github.com/sipcapture/homer-core/src/utils/logging"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// RecoverOptions makes a panic in a gRPC handler fail that call with Internal.
// grpc-go does not recover, so without this one request that panics ends the
// process, with every other query and the ingest that run in it.
func RecoverOptions() []grpc.ServerOption {
	return []grpc.ServerOption{
		grpc.ChainUnaryInterceptor(recoverUnary),
		grpc.ChainStreamInterceptor(recoverStream),
	}
}

func recoverUnary(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp interface{}, err error) {
	defer func() {
		if r := recover(); r != nil {
			resp, err = nil, panicError(info.FullMethod, r)
		}
	}()
	return handler(ctx, req)
}

func recoverStream(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = panicError(info.FullMethod, r)
		}
	}()
	return handler(srv, ss)
}

// panicError logs the panic with its stack and returns the error for the
// caller, which does not get the details.
func panicError(method string, recovered interface{}) error {
	logger.Error(fmt.Sprintf("gRPC %s: panic: %v\n%s", method, recovered, debug.Stack()))
	return status.Error(codes.Internal, "internal error")
}
