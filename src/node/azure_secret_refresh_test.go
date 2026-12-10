// Copyright (C) 2026 Homer Server Contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package node

import (
	"database/sql"
	"testing"
	"time"

	"github.com/sipcapture/homer-core/src/config"

	_ "github.com/duckdb/duckdb-go/v2"
)

func TestNodeUsesCredentialChain(t *testing.T) {
	cases := []struct {
		name    string
		volumes []config.VolumeConfig
		want    bool
	}{
		{name: "no volumes", volumes: nil, want: false},
		{name: "s3 with static key", volumes: []config.VolumeConfig{{Type: "s3", S3AccessKeyID: "AKIA..."}}, want: false},
		{name: "s3 with custom endpoint", volumes: []config.VolumeConfig{{Type: "s3", S3Endpoint: "minio.local:9000"}}, want: false},
		{name: "s3 empty keys native AWS", volumes: []config.VolumeConfig{{Type: "s3"}}, want: true},
		{
			name:    "azure with account key",
			volumes: []config.VolumeConfig{{Type: "azure", AzureAccountKey: "k"}},
			want:    false,
		},
		{
			name:    "azure with connection string",
			volumes: []config.VolumeConfig{{Type: "azure", AzureConnectionString: "cs"}},
			want:    false,
		},
		{
			name:    "azure with no key and no connection string",
			volumes: []config.VolumeConfig{{Type: "azure", AzureAccountName: "acct"}},
			want:    true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &config.NodeConfig{DuckLake: config.DuckLakeConfig{Volumes: tc.volumes}}
			if got := nodeUsesCredentialChain(cfg); got != tc.want {
				t.Errorf("nodeUsesCredentialChain() = %v, want %v", got, tc.want)
			}
		})
	}
}

// TestRefreshCredentialChainSecrets_RecreatesAzure proves the refresh
// actually reaches DuckDB: it drops and recreates the credential_chain
// secret for an Azure volume, leaving a static-key volume's secret alone.
// CREATE SECRET for credential_chain never resolves credentials itself (only
// first use does, per DuckDB's azure extension), so this cannot hang like
// the write-path tests that go on to ATTACH/glob.
func TestRefreshCredentialChainSecrets_RecreatesAzure(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatalf("open duckdb: %v", err)
	}
	defer db.Close()

	if _, err := db.Exec("INSTALL azure; LOAD azure;"); err != nil {
		t.Skipf("azure extension unavailable: %v", err)
	}

	n := &Node{
		db: db,
		config: &config.NodeConfig{
			DuckLake: config.DuckLakeConfig{
				Volumes: []config.VolumeConfig{
					{Name: "cold", Type: "azure", AzureAccountName: "chainacct"},
					{Name: "static", Type: "azure", AzureAccountName: "statacct", AzureAccountKey: "key"},
				},
			},
		},
	}

	n.refreshCredentialChainSecrets()

	assertNodeSecret(t, db, "azure_secret_cold", true)
	assertNodeSecret(t, db, "azure_secret_static", false)
}

// TestRefreshCredentialChainSecrets_RecreatesS3 is the S3 counterpart:
// empty keys + no custom endpoint become PROVIDER credential_chain (the
// node used to skip CREATE SECRET entirely, which is why #980's SQL
// console survived while TSM died). Static-key volumes are left alone.
func TestRefreshCredentialChainSecrets_RecreatesS3(t *testing.T) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		t.Fatalf("open duckdb: %v", err)
	}
	defer db.Close()

	if _, err := db.Exec("LOAD httpfs;"); err != nil {
		t.Skipf("httpfs extension unavailable: %v", err)
	}
	if _, err := db.Exec("LOAD aws;"); err != nil {
		t.Skipf("aws extension unavailable: %v", err)
	}
	// The aws extension resolves the chain when it creates the secret and
	// refuses to create one from a chain that gives nothing. Give the chain
	// its first link, so the test does not depend on the credentials of the
	// machine it runs on (it failed wherever there were none).
	t.Setenv("AWS_ACCESS_KEY_ID", "AKIAHOMERTESTCHAIN")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "chain-secret-for-the-test")
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")

	n := &Node{
		db: db,
		config: &config.NodeConfig{
			DuckLake: config.DuckLakeConfig{
				Volumes: []config.VolumeConfig{
					{Name: "cold", Type: "s3", S3Region: "us-east-1"},
					{Name: "static", Type: "s3", S3AccessKeyID: "AKIA...", S3SecretKey: "secret", S3Region: "us-east-1"},
				},
			},
		},
	}

	n.refreshCredentialChainSecrets()

	assertNodeSecret(t, db, "s3_secret_cold", true)
	assertNodeSecret(t, db, "s3_secret_static", false)

	// A refresh while the chain gives nothing keeps the secret that is there.
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", "/nonexistent")
	t.Setenv("AWS_CONFIG_FILE", "/nonexistent")
	n.refreshCredentialChainSecrets()
	assertNodeSecret(t, db, "s3_secret_cold", true)
}

// TestRefreshCredentialChainSecrets_NilDBIsNoOp is a defensive smoke: a node
// that hasn't attached yet must not panic when the ticker fires early.
func TestRefreshCredentialChainSecrets_NilDBIsNoOp(t *testing.T) {
	n := &Node{config: &config.NodeConfig{DuckLake: config.DuckLakeConfig{
		Volumes: []config.VolumeConfig{{Name: "cold", Type: "azure"}},
	}}}
	n.refreshCredentialChainSecrets() // must not panic
}

// TestRefreshCredentialChainSecrets_HoldsRefreshMu: FlightSQL catalog reconnect
// closes n.db under refreshMu. DROP SECRET must take the same mutex so it
// cannot run against a handle that refreshCatalog is about to Close.
func TestRefreshCredentialChainSecrets_HoldsRefreshMu(t *testing.T) {
	n := &Node{config: &config.NodeConfig{DuckLake: config.DuckLakeConfig{
		Volumes: []config.VolumeConfig{{Name: "cold", Type: "azure"}},
	}}}
	n.refreshMu.Lock()
	started := make(chan struct{})
	done := make(chan struct{})
	go func() {
		close(started)
		n.refreshCredentialChainSecrets()
		close(done)
	}()
	<-started
	select {
	case <-done:
		t.Fatal("refreshCredentialChainSecrets returned while refreshMu is held")
	case <-time.After(80 * time.Millisecond):
	}
	n.refreshMu.Unlock()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("refreshCredentialChainSecrets did not return after refreshMu was released")
	}
}

// TestStopCredentialChainRefresh_WaitsForInFlight: Stop must join the refresh
// goroutine before closing n.db, otherwise DROP SECRET can run on a closed handle.
func TestStopCredentialChainRefresh_WaitsForInFlight(t *testing.T) {
	n := &Node{}
	n.stopSecretRefresh = make(chan struct{})
	stop := n.stopSecretRefresh // as in Start: the field is cleared by stopCredentialChainRefresh
	n.secretRefreshWg.Add(1)
	started := make(chan struct{})
	go func() {
		defer n.secretRefreshWg.Done()
		close(started)
		<-stop
		time.Sleep(80 * time.Millisecond)
	}()
	<-started
	start := time.Now()
	n.stopCredentialChainRefresh()
	if time.Since(start) < 50*time.Millisecond {
		t.Fatal("expected stopCredentialChainRefresh to wait for the in-flight goroutine")
	}
	n.stopCredentialChainRefresh() // second call must be a no-op
}

func assertNodeSecret(t *testing.T, db *sql.DB, name string, wantExists bool) {
	t.Helper()
	var count int
	row := db.QueryRow("SELECT COUNT(*) FROM duckdb_secrets() WHERE name = '" + name + "'")
	if err := row.Scan(&count); err != nil {
		t.Skipf("duckdb_secrets() query unavailable: %v", err)
	}
	exists := count > 0
	if exists != wantExists {
		t.Errorf("secret %q exists=%v, want %v", name, exists, wantExists)
	}
}
