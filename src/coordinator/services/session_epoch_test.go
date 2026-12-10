// Copyright (C) 2026 Homer Server Contributors
//
// SPDX-License-Identifier: AGPL-3.0-or-later

package services

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"
)

func openDuckDBSettingsForTest(t *testing.T) *sql.DB {
	t.Helper()
	db, err := OpenSettingsDB(filepath.Join(t.TempDir(), "settings.duckdb"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := EnsureSettingsSchema(db); err != nil {
		t.Fatal(err)
	}
	return db
}

func TestSessionEpochFollowsAccountChanges(t *testing.T) {
	sessionEpochFollowsAccountChanges(t, openDuckDBSettingsForTest(t))
}

func TestPostgresSessionEpochFollowsAccountChanges(t *testing.T) {
	sessionEpochFollowsAccountChanges(t, openPostgresSettingsForTest(t))
}

// The session epoch is what ends the sessions of an account. It has to move
// on the changes that take rights away or replace a credential, and stay put
// on the ones that do not, or every profile edit would sign the user out.
func sessionEpochFollowsAccountChanges(t *testing.T, db *sql.DB) {
	ctx := context.Background()
	users := NewUserService(db)
	tokens := NewAuthTokenService(db)

	id, err := users.CreateUser(ctx, "bob", "bob's first password", "bob@example.test", "Bob", true, true)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	epoch := func() int64 {
		t.Helper()
		u, err := users.GetUserByID(ctx, id)
		if err != nil {
			t.Fatalf("read: %v", err)
		}
		state, err := users.AccountState(ctx, "Bob ")
		if err != nil {
			t.Fatalf("account state: %v", err)
		}
		if !state.Exists || state.SessionEpoch != u.SessionEpoch || state.Active != u.IsActive {
			t.Fatalf("account state %+v does not match the row (epoch %d, active %t)", state, u.SessionEpoch, u.IsActive)
		}
		return u.SessionEpoch
	}
	start := epoch()
	if start == 0 {
		t.Fatal("a new account starts on epoch 0, the epoch of tokens issued before the upgrade")
	}

	str := func(s string) *string { return &s }
	flag := func(b bool) *bool { return &b }
	update := func(email, password, name *string, admin, active *bool) {
		t.Helper()
		if ok, err := users.UpdateUser(ctx, id, email, password, name, admin, active); err != nil || !ok {
			t.Fatalf("update: %t %v", ok, err)
		}
	}
	link := func(issuer, subject string) {
		t.Helper()
		if err := users.SetOAuthIdentity(ctx, id, issuer, subject); err != nil {
			t.Fatalf("link %q %q: %v", issuer, subject, err)
		}
	}

	want := start
	for _, step := range []struct {
		name  string
		apply func()
		moves bool
	}{
		{"email and display name", func() { update(str("robert@example.test"), nil, str("Robert"), nil, nil) }, false},
		{"same role and state", func() { update(nil, nil, nil, flag(true), flag(true)) }, false},
		{"password", func() { update(nil, str("bob's second password"), nil, nil, nil) }, true},
		{"demoted", func() { update(nil, nil, nil, flag(false), nil) }, true},
		{"promoted", func() { update(nil, nil, nil, flag(true), nil) }, true},
		{"disabled", func() { update(nil, nil, nil, nil, flag(false)) }, true},
		{"enabled", func() { update(nil, nil, nil, nil, flag(true)) }, true},
		{"first identity-provider link", func() { link("https://idp.example.test", "subject-1") }, false},
		{"same link written again", func() { link("https://idp.example.test", "subject-1") }, false},
		{"link replaced", func() { link("https://idp.example.test", "subject-2") }, true},
		{"link removed", func() { link("", "") }, true},
	} {
		step.apply()
		if step.moves {
			want++
		}
		if got := epoch(); got != want {
			t.Fatalf("%s: session epoch moved by %d, want %d", step.name, got-start, want-start)
		}
	}

	if _, err := users.UpdateUser(ctx, id, nil, str("  "), nil, nil, nil); err != ErrEmptyPassword {
		t.Fatalf("blank password: got %v want ErrEmptyPassword", err)
	}
	if _, err := users.CreateUser(ctx, "carol", "", "carol@example.test", "", false, true); err != ErrEmptyPassword {
		t.Fatalf("user without a password: got %v want ErrEmptyPassword", err)
	}
	if _, err := users.Authenticate(ctx, "bob", ""); err == nil {
		t.Fatal("login with an empty password")
	}

	// API tokens act as their creator. They are switched off with the admin
	// rights or the account they stand for, and only those.
	active := func(guid string) bool {
		t.Helper()
		item, err := tokens.GetByGUID(ctx, guid)
		if err != nil || item == nil {
			t.Fatalf("read token %s: %+v %v", guid, item, err)
		}
		return item.Active
	}
	issue := func(creator string) string {
		t.Helper()
		item, err := tokens.Create(ctx, AuthTokenItem{CreatorGUID: creator, Name: "automation", Active: true})
		if err != nil {
			t.Fatalf("create token: %v", err)
		}
		return item.GUID
	}
	other := issue("alice")
	demoted := issue("Bob")
	update(nil, nil, nil, flag(false), nil)
	if active(demoted) {
		t.Fatal("the API token of a demoted administrator stayed active")
	}
	deleted := issue("bob")
	if ok, err := users.DeleteUser(ctx, id); err != nil || !ok {
		t.Fatalf("delete: %t %v", ok, err)
	}
	if active(deleted) {
		t.Fatal("the API token of a deleted account stayed active")
	}
	if !active(other) {
		t.Fatal("the API token of another account was switched off")
	}
	if state, err := users.AccountState(ctx, "bob"); err != nil || state.Exists {
		t.Fatalf("account state after delete: %+v %v", state, err)
	}

	// The name is free again, and its new owner is not on the old epoch.
	if id, err = users.CreateUser(ctx, "bob", "somebody else's password", "bob2@example.test", "", false, true); err != nil {
		t.Fatalf("create again: %v", err)
	}
	if got := epoch(); got == want+1 || got == start || got == 0 {
		t.Fatalf("a re-created account landed on a used epoch: %d", got)
	}
}

// A settings database written by an earlier release has no session_epoch
// column. The schema step adds it, and existing rows read as epoch 0, which is
// what the tokens issued by that release carry.
func TestSessionEpochColumnIsAddedOnUpgrade(t *testing.T) {
	db := openDuckDBSettingsForTest(t)
	ctx := context.Background()
	if _, err := db.ExecContext(ctx, `ALTER TABLE users DROP COLUMN session_epoch`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO users (username, password_hash, email, full_name, is_admin, is_active, created_at, updated_at)
		VALUES ('admin', 'x', '', '', true, true, current_timestamp, current_timestamp)`); err != nil {
		t.Fatal(err)
	}
	if err := EnsureSettingsSchema(db); err != nil {
		t.Fatalf("schema upgrade: %v", err)
	}
	state, err := NewUserService(db).AccountState(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if !state.Exists || !state.Active || state.SessionEpoch != 0 {
		t.Fatalf("account from before the upgrade: %+v", state)
	}
}

// TestAccountStateSurvivesAShortDatabaseOutage: every request with a session
// asks for the state of its account. When the user database does not answer,
// the last answer is used for accountStateGrace, so a slow database does not
// turn every request into a 503. After that the error is returned.
func TestAccountStateSurvivesAShortDatabaseOutage(t *testing.T) {
	ctx := context.Background()
	db := openDuckDBSettingsForTest(t)
	users := NewUserService(db)
	if _, err := users.CreateUser(ctx, "bob", "bob's first password", "bob@example.test", "Bob", false, true); err != nil {
		t.Fatalf("create: %v", err)
	}
	known, err := users.AccountState(ctx, "bob")
	if err != nil || !known.Exists || !known.Active {
		t.Fatalf("state before the outage: %+v, %v", known, err)
	}

	expire := func(ago time.Duration) {
		users.accounts.mu.Lock()
		defer users.accounts.mu.Unlock()
		answer := users.accounts.entries[accountKey("bob")]
		answer.expires = time.Now().Add(-ago)
		users.accounts.entries[accountKey("bob")] = answer
	}
	_ = db.Close()

	expire(time.Second)
	if state, err := users.AccountState(ctx, "bob"); err != nil || state != known {
		t.Fatalf("one second after the answer expired: %+v, %v; want the last answer", state, err)
	}
	// An account nobody asked about before has no last answer.
	if _, err := users.AccountState(ctx, "alice"); err == nil {
		t.Fatal("unknown account during the outage: no error")
	}
	expire(accountStateGrace + time.Second)
	if _, err := users.AccountState(ctx, "bob"); err == nil {
		t.Fatal("the last answer is still used after accountStateGrace")
	}
}
