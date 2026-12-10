// Copyright (C) 2026 Homer Server Contributors
// SPDX-License-Identifier: AGPL-3.0-or-later

package ducklake

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

func TestRedactCredentials(t *testing.T) {
	cases := []struct{ in, secret, keep string }{
		{
			in:     `IO Error: Failed to query most recent snapshot for DuckLake: Unable to connect to Postgres at "postgresql://homer:s3cr3t-pw@db.example:5432/homer_catalog?sslmode=require": connection to server at "db.example", port 5432 failed`,
			secret: "s3cr3t-pw",
			keep:   `db.example:5432/homer_catalog?sslmode=require": connection to server at "db.example", port 5432 failed`,
		},
		{in: "Unable to connect to Postgres at postgres://homer:p%40ss%2Fword@10.0.0.5/db: timeout", secret: "p%40ss%2Fword", keep: "@10.0.0.5/db: timeout"},
		{in: "ATTACH 'ducklake:postgres:postgresql://u:pw123456@h/db' failed", secret: "pw123456", keep: "@h/db' failed"},
		{in: "connect failed: host=db.example port=5432 dbname=homer user=homer password=s3cr3t-pw sslmode=require", secret: "s3cr3t-pw", keep: "host=db.example port=5432 dbname=homer user=homer password=[redacted] sslmode=require"},
		{in: `connect failed: host=db user=homer password='two words\' and more' dbname=homer`, secret: "two words", keep: "password=[redacted] dbname=homer"},
		{in: "connect failed: PASSWORD = hunter2hunter2, retrying", secret: "hunter2hunter2", keep: ", retrying"},
		{in: "CREATE SECRET s (TYPE s3, KEY_ID 'AKIA', SECRET='abcdefSECRETKEY') failed", secret: "abcdefSECRETKEY", keep: "KEY_ID 'AKIA'"},
		{in: "mysql://root:toor1234@127.0.0.1:3306/x unreachable", secret: "toor1234", keep: "@127.0.0.1:3306/x unreachable"},
		// A name that only ends in one of the words, as the S3 settings do.
		{in: "SET s3_secret_access_key='abcdefSECRETKEY' failed", secret: "abcdefSECRETKEY", keep: "s3_secret_access_key=[redacted] failed"},
		{in: "request failed: aws_secret_access_key=abcdefSECRETKEY region=eu-central-1", secret: "abcdefSECRETKEY", keep: "region=eu-central-1"},
		{in: "request failed: AWS_SESSION_TOKEN=FwoGZXIvYXdzEJr region=eu", secret: "FwoGZXIvYXdzEJr", keep: "region=eu"},
		{in: "azure: AccountKey missing in connection_string='DefaultEndpointsProtocol=https;AccountName=a;AccountKey=Zm9vYmFy'", secret: "Zm9vYmFy", keep: "azure: AccountKey missing"},
		// CREATE SECRET quotes its options without an equals sign.
		{in: "CREATE SECRET s (TYPE s3, KEY_ID 'AKIA', SECRET 'abcdefSECRETKEY', REGION 'eu') failed", secret: "abcdefSECRETKEY", keep: "KEY_ID 'AKIA', SECRET [redacted], REGION 'eu') failed"},
		{in: "CREATE SECRET p (TYPE postgres, HOST 'db', PASSWORD 'hunter2hunter2') failed", secret: "hunter2hunter2", keep: "HOST 'db', PASSWORD [redacted]) failed"},
		{in: "CREATE SECRET a (TYPE azure, CONNECTION_STRING 'AccountName=a;AccountKey=Zm9vYmFy') failed", secret: "Zm9vYmFy", keep: "TYPE azure, CONNECTION_STRING [redacted]) failed"},
		{in: "CREATE SECRET h (TYPE http, BEARER_TOKEN 'tok-123456789') failed", secret: "tok-123456789", keep: "BEARER_TOKEN [redacted]) failed"},
	}
	for _, c := range cases {
		got := RedactCredentials(c.in)
		if strings.Contains(got, c.secret) {
			t.Errorf("secret %q left in %q", c.secret, got)
		}
		if !strings.Contains(got, c.keep) {
			t.Errorf("diagnostic %q lost from %q", c.keep, got)
		}
	}
}

func TestRedactCredentialsLeavesOtherTextAlone(t *testing.T) {
	for _, text := range []string{
		`Binder Error: Referenced column "user@example.com" not found`,
		`Parser Error: syntax error at or near "FROM"`,
		`IO Error: No files found that match the pattern "s3://bucket/path/*.parquet"`,
		`Invalid Input Error: No magic bytes found at end of file 's3://bucket/main/hep_proto_1_call/x.parquet'`,
		`Conversion Error: Could not convert string 'sip:alice@example.com' to INT32`,
		`HTTP Error: Unable to connect to server (https://s3.example.com/bucket/key)`,
		`Catalog Error: Table with name password_resets does not exist!`,
		`Binder Error: Referenced column "secret" not found in FROM clause!`,
		`Parser Error: syntax error at or near "token"`,
		`Conversion Error: Could not convert string 'token' to INT32`,
		`Binder Error: column "password_hash" must appear in the GROUP BY clause`,
		``,
	} {
		if got := RedactCredentials(text); got != text {
			t.Errorf("changed %q into %q", text, got)
		}
	}
}

func TestRedactError(t *testing.T) {
	if RedactError(nil) != nil {
		t.Fatal("nil error became non-nil")
	}
	plain := errors.New("Catalog Error: table does not exist")
	if RedactError(plain) != plain {
		t.Error("an error without credentials was replaced")
	}
	wrapped := fmt.Errorf("Unable to connect to Postgres at postgresql://u:hunter2hunter2@h/db: %w", io.ErrUnexpectedEOF)
	got := RedactError(wrapped)
	if strings.Contains(got.Error(), "hunter2hunter2") {
		t.Errorf("password left in %q", got)
	}
	if !errors.Is(got, io.ErrUnexpectedEOF) {
		t.Error("errors.Is no longer finds the cause")
	}
}
