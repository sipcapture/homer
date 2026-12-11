// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package coordinator

import (
	"context"
	"strings"

	"github.com/sipcapture/homer-core/src/coordinator/sqlvalidator"
	"github.com/sipcapture/homer-core/src/fsqlauth"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The FlightSQL proxy knows two kinds of token.
//
// flightsql_server.auth_token is one value shared by every client that was
// given it: a Grafana data source, a notebook, a script. It names nobody and
// cannot be taken back from one of them. With coordinator.raw_sql "admin"
// (the default) it runs restricted SQL: SELECT with a fixed list of functions.
//
// An API token (Settings → Auth tokens) belongs to the administrator who made
// it, has a name, an expiry and a call limit, can be deleted alone, and stops
// working when its account is disabled. It runs the SQL an administrator may
// send through the HTTP API.

// apiTokenLookup reports whether raw is a valid API token and whether it
// belongs to an administrator.
type apiTokenLookup func(ctx context.Context, raw string) (admin, ok bool)

// SetAccess tells the proxy who may send which SQL. everyone is
// coordinator.raw_sql "all": each accepted token runs full SQL, as before
// restricted SQL existed.
func (p *flightSQLProxy) SetAccess(everyone bool, lookup apiTokenLookup) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.rawSQLEveryone = everyone
	p.apiTokens = lookup
}

// authorize decides whether the call is accepted and whether it may send
// full SQL.
func (p *flightSQLProxy) authorize(ctx context.Context) (bool, error) {
	p.mu.RLock()
	everyone, lookup := p.rawSQLEveryone, p.apiTokens
	p.mu.RUnlock()

	shared := strings.TrimSpace(p.cfg.AuthToken)
	// The shared token is checked first: it costs no database query.
	if shared != "" && fsqlauth.CheckIncoming(ctx, shared) == nil {
		return everyone, nil
	}
	if lookup != nil {
		for _, raw := range fsqlauth.IncomingTokens(ctx) {
			if admin, ok := lookup(ctx, raw); ok {
				return admin || everyone, nil
			}
		}
	}
	// No shared token is configured: the proxy is open, as it was. An open
	// proxy gets what the shared token would get.
	if shared == "" {
		return everyone, nil
	}
	return false, status.Error(codes.Unauthenticated, "invalid or missing Bearer token")
}

// validateStatement checks SQL a client sent, for the access the call has.
func validateStatement(ctx context.Context, query string) error {
	if fsqlauth.FullSQL(ctx) {
		return sqlvalidator.ValidateRawSQL(query)
	}
	return sqlvalidator.ValidateRestrictedSQL(query)
}

func (p *flightSQLProxy) serverOptions() []grpc.ServerOption {
	return fsqlauth.LevelOptions(p.authorize)
}
