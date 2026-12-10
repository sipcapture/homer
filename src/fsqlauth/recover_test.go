// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package fsqlauth

import (
	"context"
	"net"
	"testing"
	"time"

	"github.com/apache/arrow-go/v18/arrow/flight"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// panickingFlight panics in a unary call and in a stream.
type panickingFlight struct {
	flight.BaseFlightServer
}

func (panickingFlight) GetFlightInfo(context.Context, *flight.FlightDescriptor) (*flight.FlightInfo, error) {
	panic("unary handler failed")
}

func (panickingFlight) DoGet(*flight.Ticket, flight.FlightService_DoGetServer) error {
	var rows []int
	_ = rows[3]
	return nil
}

// A panic in a handler must fail that call and leave the server running.
// Without the interceptors grpc-go lets it end the process, and this test
// binary with it.
func TestPanicInHandlerDoesNotEndTheServer(t *testing.T) {
	for name, token := range map[string]string{"without token": "", "with token": "secret"} {
		t.Run(name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			server := grpc.NewServer(ServerOptions(token)...)
			flight.RegisterFlightServiceServer(server, &panickingFlight{})
			go func() { _ = server.Serve(listener) }()
			defer server.Stop()

			conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			client := flight.NewFlightServiceClient(conn)

			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if token != "" {
				ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
			}

			for i := 0; i < 2; i++ {
				_, err := client.GetFlightInfo(ctx, &flight.FlightDescriptor{})
				if status.Code(err) != codes.Internal {
					t.Fatalf("unary call %d: %v, want Internal", i, err)
				}
				if msg := status.Convert(err).Message(); msg != "internal error" {
					t.Errorf("unary call %d: the caller is told %q", i, msg)
				}

				stream, err := client.DoGet(ctx, &flight.Ticket{})
				if err == nil {
					_, err = stream.Recv()
				}
				if status.Code(err) != codes.Internal {
					t.Fatalf("stream %d: %v, want Internal", i, err)
				}
			}
		})
	}
}
