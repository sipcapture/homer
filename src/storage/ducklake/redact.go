// Copyright (C) 2026 Homer Server Contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package ducklake

import "regexp"

// secretValue is a quoted text or a run of characters up to the next
// separator.
const secretValue = `'(?:[^'\\]|\\.|'')*'|[^\s;,)"']+`

var (
	// scheme://user:password@host and scheme://user@host.
	urlCredentials = regexp.MustCompile(`(?i)\b([a-z][a-z0-9+.\-]*://)[^\s/@"'<>]+@`)
	// password=value and password='va lue' in a libpq connection string, and
	// the same for a setting or an option whose name holds one of the words:
	// s3_secret_access_key = '...', aws_session_token=..., AZURE_ACCOUNT_KEY=...
	keywordPassword = regexp.MustCompile(`(?i)\b([a-z0-9_]*(?:password|passwd|pwd|secret|session_token|sas_token|bearer_token|account_key|access_key|connection_string)[a-z0-9_]*)(\s*=\s*)(` + secretValue + `)`)
	// The CREATE SECRET form, which has no equals sign: SECRET 'value'.
	secretOption = regexp.MustCompile(`(?i)\b(secret|password|session_token|sas_token|bearer_token|token|account_key|connection_string|client_secret)(\s+)('(?:[^'\\]|\\.|'')*')`)
)

// RedactCredentials removes credentials from text that may quote a connection
// string. DuckDB and its extensions put the string they connect with into
// their errors: when a PostgreSQL DuckLake catalog is unreachable, every query
// fails with `Unable to connect to Postgres at "postgresql://user:password@host/db"`.
// The node returns query errors to the caller and logs them.
func RedactCredentials(text string) string {
	text = urlCredentials.ReplaceAllString(text, "${1}[redacted]@")
	text = keywordPassword.ReplaceAllString(text, "${1}${2}[redacted]")
	return secretOption.ReplaceAllString(text, "${1}${2}[redacted]")
}

// RedactError returns err with RedactCredentials applied to its text. The
// original error stays reachable through errors.Is and errors.As.
func RedactError(err error) error {
	if err == nil {
		return nil
	}
	text := RedactCredentials(err.Error())
	if text == err.Error() {
		return err
	}
	return &redactedError{err: err, text: text}
}

type redactedError struct {
	err  error
	text string
}

func (e *redactedError) Error() string { return e.text }
func (e *redactedError) Unwrap() error { return e.err }
