// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package fsqlauth

import (
	"context"
	"strings"

	"google.golang.org/grpc"
)

// A FlightSQL server of Homer may know more than one token, and what a caller
// may send depends on the token it came with. The interceptors here decide
// that once per call and carry the answer in the context.

type fullSQLKey struct{}

// Authorize decides whether a call is accepted, and whether it may send any
// SQL the validator accepts (full) or restricted SQL only.
type Authorize func(ctx context.Context) (full bool, err error)

// FullSQL reports whether the call was authorized for full SQL. A context
// that did not pass the interceptors gets restricted SQL.
func FullSQL(ctx context.Context) bool {
	full, _ := ctx.Value(fullSQLKey{}).(bool)
	return full
}

// WithFullSQL marks ctx the way the interceptors do. Tests use it.
func WithFullSQL(ctx context.Context, full bool) context.Context {
	return context.WithValue(ctx, fullSQLKey{}, full)
}

// LevelOptions returns the recovery interceptors and interceptors that call
// authorize for every call except the Flight Handshake.
func LevelOptions(authorize Authorize) []grpc.ServerOption {
	return append(RecoverOptions(),
		grpc.ChainUnaryInterceptor(func(ctx context.Context, req interface{}, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
			full, err := authorize(ctx)
			if err != nil {
				return nil, err
			}
			return handler(WithFullSQL(ctx, full), req)
		}),
		grpc.ChainStreamInterceptor(func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
			// Handshake carries no token; the flight server answers it itself.
			if strings.HasSuffix(info.FullMethod, "/Handshake") {
				return handler(srv, ss)
			}
			full, err := authorize(ss.Context())
			if err != nil {
				return err
			}
			return handler(srv, &levelStream{ServerStream: ss, ctx: WithFullSQL(ss.Context(), full)})
		}),
	)
}

type levelStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *levelStream) Context() context.Context { return s.ctx }
