// Copyright (C) 2025 Homer Server Contributors
//
// This program is free software: you can redistribute it and/or modify
// it under the terms of the GNU Affero General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.

package services

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/sipcapture/homer-core/src/coordinator/sqlvalidator"
	"github.com/sipcapture/homer-core/src/passwordhash"
)

// User represents a user in the system
type User struct {
	ID           int64     `json:"id"`
	Username     string    `json:"username"`
	Name         string    `json:"name,omitempty"` // display name (DB: full_name)
	PasswordHash string    `json:"-"`
	Email        string    `json:"email,omitempty"`
	IsAdmin      bool      `json:"admin"`
	IsActive     bool      `json:"active"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
	// OAuthIssuer and OAuthSubject are the OIDC iss+sub binding. Empty means
	// the row has never been linked to an identity provider.
	OAuthIssuer  string `json:"oauth_issuer,omitempty"`
	OAuthSubject string `json:"oauth_subject,omitempty"`

	// SessionEpoch is copied into every session token issued for this
	// account. It changes when the password, the admin flag, the active flag
	// or the identity-provider link changes, which ends the sessions issued
	// before that.
	SessionEpoch int64 `json:"-"`

	// AuthSource and ExternalID are set by the authenticator that accepted
	// this login. They are not columns in the users table.
	// AuthSource is AuthSourceInternal or AuthSourceLDAP.
	// ExternalID is the LDAP DN when AuthSource is LDAP.
	AuthSource string `json:"-"`
	ExternalID string `json:"-"`
}

// Authentication sources recorded on a session. Empty means a local account
// (tokens issued before auth_source existed, or an internal login).
const (
	AuthSourceInternal = "internal"
	AuthSourceLDAP     = "ldap"
	AuthSourceOAuth    = "oauth"
)

const userSelectColumns = `id, username, password_hash, email, full_name, is_admin, is_active, created_at, updated_at, oauth_issuer, oauth_subject, session_epoch`

// ErrOAuthIdentityTaken means another user already has this iss+sub pair.
var ErrOAuthIdentityTaken = errors.New("oauth identity already linked to another user")

// ErrOAuthIdentityAlreadySet means this user is already linked to a different identity.
var ErrOAuthIdentityAlreadySet = errors.New("user is already linked to another identity")

// UserService handles user management through FlightSQL
type UserService struct {
	db       *sql.DB
	accounts accountCache
}

// ErrAuthBackendUnavailable is returned when a password could not be checked
// because the directory or the user database did not answer. It says nothing
// about the password, so it is not a failed attempt.
var ErrAuthBackendUnavailable = errors.New("authentication backend unavailable")

// ErrEmptyPassword is returned when a new password is empty or only spaces.
var ErrEmptyPassword = errors.New("password must not be empty")

// bumpSessionEpoch is the SET clause that ends an account's sessions.
const bumpSessionEpoch = "session_epoch = coalesce(session_epoch, 0) + 1"

// newSessionEpoch returns a random starting epoch for a new account. It is
// never 0, which is what rows and tokens from before the column carry, and it
// fits a JSON number without losing precision.
func newSessionEpoch() (int64, error) {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return 0, fmt.Errorf("session epoch: %w", err)
	}
	return int64(binary.BigEndian.Uint64(buf[:])>>12) + 1, nil
}

// AccountState is what a request needs to know about the account behind its
// session.
type AccountState struct {
	Exists       bool
	Active       bool
	SessionEpoch int64
}

// accountStateTTL bounds how long another coordinator replica keeps accepting
// a session after an account changed. The replica that made the change drops
// its answers at once.
const accountStateTTL = 5 * time.Second

// accountStateGrace is how long past accountStateTTL an answer is still used
// when the user database does not answer. Without it every request with a
// session got 503 for as long as the database was slow or away, although the
// coordinator knew a few seconds earlier that the session was good. An account
// that is disabled during such an outage keeps its sessions for this long.
const accountStateGrace = time.Minute

const accountCacheLimit = 10000

type accountAnswer struct {
	state   AccountState
	expires time.Time
}

type accountCache struct {
	mu      sync.Mutex
	entries map[string]accountAnswer
	// changes counts resets, so an answer read before a change is not stored
	// after it.
	changes uint64
}

func accountKey(username string) string {
	return strings.ToLower(strings.TrimSpace(username))
}

func (a *accountCache) get(key string, now time.Time) (state AccountState, ok bool, changes uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	answer, ok := a.entries[key]
	if !ok || !now.Before(answer.expires) {
		return AccountState{}, false, a.changes
	}
	return answer.state, true, a.changes
}

// stale returns the last answer for key when it expired no more than
// accountStateGrace ago.
func (a *accountCache) stale(key string, now time.Time) (AccountState, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	answer, ok := a.entries[key]
	if !ok || !now.Before(answer.expires.Add(accountStateGrace)) {
		return AccountState{}, false
	}
	return answer.state, true
}

func (a *accountCache) put(key string, state AccountState, now time.Time, changes uint64) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.changes != changes {
		return
	}
	if a.entries == nil || len(a.entries) >= accountCacheLimit {
		a.entries = make(map[string]accountAnswer)
	}
	a.entries[key] = accountAnswer{state: state, expires: now.Add(accountStateTTL)}
}

func (a *accountCache) reset() {
	a.mu.Lock()
	a.entries = nil
	a.changes++
	a.mu.Unlock()
}

// AccountState reports whether the named local account exists, is active, and
// which session epoch it is on. Answers are cached for accountStateTTL.
func (s *UserService) AccountState(ctx context.Context, username string) (AccountState, error) {
	key := accountKey(username)
	now := time.Now()
	state, ok, changes := s.accounts.get(key, now)
	if ok {
		return state, nil
	}
	user, err := s.GetUserByUsername(ctx, username)
	switch {
	case err == nil && user != nil:
		state = AccountState{Exists: true, Active: user.IsActive, SessionEpoch: user.SessionEpoch}
	case err != nil && err.Error() == "user not found":
	case err != nil:
		if last, ok := s.accounts.stale(key, now); ok {
			return last, nil
		}
		return AccountState{}, err
	}
	s.accounts.put(key, state, now, changes)
	return state, nil
}

// UserListFilters represents filter and sort options for user listing
type UserListFilters struct {
	Search   string
	Username string
	Email    string
	IsAdmin  *bool
	Enabled  *bool
	Sort     string
	Limit    int
}

// NewUserService creates a new user service
func NewUserService(db *sql.DB) *UserService {
	return &UserService{db: db}
}

// Authenticate validates username and password against the users table only.
func (s *UserService) Authenticate(ctx context.Context, username, password string) (*User, error) {
	username = strings.TrimSpace(username)
	password = strings.TrimSpace(password)
	user, err := s.GetUserByUsername(ctx, username)
	if err != nil && err.Error() != "user not found" {
		return nil, fmt.Errorf("%w: %v", ErrAuthBackendUnavailable, err)
	}
	if err != nil || user == nil {
		if password != "" {
			passwordhash.VerifyAbsent(password)
		}
		return nil, fmt.Errorf("invalid credentials")
	}
	if password == "" || !s.verifyPassword(password, user.PasswordHash) {
		return nil, fmt.Errorf("invalid credentials")
	}
	if !user.IsActive {
		return nil, fmt.Errorf("user is disabled")
	}
	user.AuthSource = AuthSourceInternal
	user.ExternalID = ""
	return user, nil
}

// GetUserByUsername retrieves a user by username from DuckDB
func (s *UserService) GetUserByUsername(ctx context.Context, username string) (*User, error) {
	if s.db == nil {
		return nil, fmt.Errorf("settings db not available")
	}
	username = strings.TrimSpace(username)

	// Case-insensitive match: legacy rows may use different casing than the UI.
	const query = `
		SELECT id, username, password_hash, email, full_name, is_admin, is_active, created_at, updated_at, oauth_issuer, oauth_subject, session_epoch
		FROM users
		WHERE lower(trim(username)) = lower(trim(?))
		LIMIT 1`
	row := s.db.QueryRowContext(ctx, query, username)
	return scanUserRow(row)
}

// GetUserByEmail retrieves a user by email (case-insensitive). Returns nil, error if not found.
func (s *UserService) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	if s.db == nil {
		return nil, fmt.Errorf("settings db not available")
	}
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, fmt.Errorf("user not found")
	}
	const query = `
		SELECT id, username, password_hash, email, full_name, is_admin, is_active, created_at, updated_at, oauth_issuer, oauth_subject, session_epoch
		FROM users
		WHERE lower(trim(email)) = lower(trim(?))
		LIMIT 1`
	row := s.db.QueryRowContext(ctx, query, email)
	return scanUserRow(row)
}

// GetUserByID retrieves a user by ID
func (s *UserService) GetUserByID(ctx context.Context, id int64) (*User, error) {
	if s.db == nil {
		return nil, fmt.Errorf("settings db not available")
	}

	query := fmt.Sprintf(`
		SELECT id, username, password_hash, email, full_name, is_admin, is_active, created_at, updated_at, oauth_issuer, oauth_subject, session_epoch 
		FROM users 
		WHERE id = %d 
		LIMIT 1
	`, id)
	row := s.db.QueryRowContext(ctx, query)
	return scanUserRow(row)
}

// ListUsersFiltered returns users with filtering and sorting
func (s *UserService) ListUsersFiltered(ctx context.Context, filters UserListFilters) ([]*User, error) {
	if s.db == nil {
		return nil, fmt.Errorf("settings db not available")
	}

	where := make([]string, 0)

	if filters.Search != "" {
		value := "%" + sqlvalidator.SafeString(filters.Search) + "%"
		where = append(where, fmt.Sprintf("(username ILIKE '%s' OR email ILIKE '%s' OR full_name ILIKE '%s')", value, value, value))
	}
	if filters.Username != "" {
		value := "%" + sqlvalidator.SafeString(filters.Username) + "%"
		where = append(where, fmt.Sprintf("username ILIKE '%s'", value))
	}
	if filters.Email != "" {
		value := "%" + sqlvalidator.SafeString(filters.Email) + "%"
		where = append(where, fmt.Sprintf("email ILIKE '%s'", value))
	}
	if filters.IsAdmin != nil {
		where = append(where, fmt.Sprintf("is_admin = %t", *filters.IsAdmin))
	}
	if filters.Enabled != nil {
		where = append(where, fmt.Sprintf("is_active = %t", *filters.Enabled))
	}

	orderBy := "username ASC"
	if filters.Sort != "" {
		if err := sqlvalidator.ValidateExpression(filters.Sort, sqlvalidator.ExprOrderBy); err != nil {
			return nil, fmt.Errorf("invalid sort expression: %w", err)
		}
		orderBy = filters.Sort
	}

	limit := filters.Limit
	if limit <= 0 {
		limit = 100
	}

	query := `SELECT id, username, password_hash, email, full_name, is_admin, is_active, created_at, updated_at, oauth_issuer, oauth_subject, session_epoch FROM users`
	if len(where) > 0 {
		query += " WHERE " + strings.Join(where, " AND ")
	}
	query += " ORDER BY " + orderBy
	query += fmt.Sprintf(" LIMIT %d", limit)

	rows, err := s.db.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	users := make([]*User, 0)
	for rows.Next() {
		user, err := scanUserRows(rows)
		if err != nil {
			return nil, err
		}
		users = append(users, user)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	return users, nil
}

// CreateUser inserts a new user and returns the new ID
func (s *UserService) CreateUser(ctx context.Context, username, password, email, displayName string, isAdmin, isActive bool) (int64, error) {
	if s.db == nil {
		return 0, fmt.Errorf("settings db not available")
	}
	password = strings.TrimSpace(password)
	if password == "" {
		return 0, ErrEmptyPassword
	}
	if passwordhash.IsDefaultSipcapturePassword(password) {
		return 0, passwordhash.ErrDefaultSipcapturePassword
	}

	passwordHash, err := passwordhash.Hash(password)
	if err != nil {
		return 0, err
	}

	// A new account starts on an epoch of its own, so a session of a deleted
	// account with the same name does not fit it.
	epoch, err := newSessionEpoch()
	if err != nil {
		return 0, err
	}

	query := fmt.Sprintf(
		`INSERT INTO users (username, password_hash, email, full_name, is_admin, is_active, created_at, updated_at, session_epoch)
		 VALUES ('%s', '%s', '%s', '%s', %t, %t, current_timestamp, current_timestamp, %d)
		 RETURNING id`,
		sqlvalidator.SafeString(username),
		sqlvalidator.SafeString(passwordHash),
		sqlvalidator.SafeString(email),
		sqlvalidator.SafeString(displayName),
		isAdmin,
		isActive,
		epoch,
	)
	defer s.accounts.reset()

	var id int64
	queryRow := s.db.QueryRowContext
	if isPostgresSettings(s.db) {
		queryRow = postgresQueryRow(s.db)
	}
	if err := queryRow(ctx, query).Scan(&id); err != nil {
		return 0, err
	}
	return id, nil
}

// UpdateUser updates user fields and returns true if updated
func (s *UserService) UpdateUser(ctx context.Context, id int64, email, password, displayName *string, isAdmin, isActive *bool) (bool, error) {
	if s.db == nil {
		return false, fmt.Errorf("settings db not available")
	}

	// A new password, a changed admin flag and a changed active flag end the
	// sessions issued before the change.
	endSessions := password != nil
	if isAdmin != nil || isActive != nil {
		current, err := s.GetUserByID(ctx, id)
		if err != nil {
			if err.Error() == "user not found" {
				return false, nil
			}
			return false, err
		}
		if isAdmin != nil && *isAdmin != current.IsAdmin {
			endSessions = true
		}
		if isActive != nil && *isActive != current.IsActive {
			endSessions = true
		}
		if isAdmin != nil && !*isAdmin && current.IsAdmin {
			// The API tokens this account issued carry its admin rights.
			if err := s.retireAPITokens(ctx, current.Username); err != nil {
				return false, err
			}
		}
	}

	set := make([]string, 0)
	if email != nil {
		set = append(set, fmt.Sprintf("email = '%s'", sqlvalidator.SafeString(*email)))
	}
	if password != nil {
		// Authenticate trims what the user types, so the stored password is
		// trimmed too. An empty one would let anybody in.
		trimmed := strings.TrimSpace(*password)
		if trimmed == "" {
			return false, ErrEmptyPassword
		}
		if passwordhash.IsDefaultSipcapturePassword(trimmed) {
			return false, passwordhash.ErrDefaultSipcapturePassword
		}
		passwordHash, err := passwordhash.Hash(trimmed)
		if err != nil {
			return false, err
		}
		set = append(set, fmt.Sprintf("password_hash = '%s'", sqlvalidator.SafeString(passwordHash)))
	}
	if displayName != nil {
		set = append(set, fmt.Sprintf("full_name = '%s'", sqlvalidator.SafeString(*displayName)))
	}
	if isAdmin != nil {
		set = append(set, fmt.Sprintf("is_admin = %t", *isAdmin))
	}
	if isActive != nil {
		set = append(set, fmt.Sprintf("is_active = %t", *isActive))
	}
	if len(set) == 0 {
		return false, fmt.Errorf("no fields to update")
	}
	set = append(set, "updated_at = current_timestamp")
	if endSessions {
		set = append(set, bumpSessionEpoch)
	}
	defer s.accounts.reset()

	query := fmt.Sprintf(
		`UPDATE users SET %s WHERE id = %d RETURNING id`,
		strings.Join(set, ", "),
		id,
	)

	var updatedID int64
	queryRow := s.db.QueryRowContext
	if isPostgresSettings(s.db) {
		queryRow = postgresQueryRow(s.db)
	}
	if err := queryRow(ctx, query).Scan(&updatedID); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// DeleteUser deletes a user and returns true if deleted
func (s *UserService) DeleteUser(ctx context.Context, id int64) (bool, error) {
	if s.db == nil {
		return false, fmt.Errorf("settings db not available")
	}

	current, err := s.GetUserByID(ctx, id)
	if err != nil {
		if err.Error() == "user not found" {
			return false, nil
		}
		return false, err
	}
	if err := s.retireAPITokens(ctx, current.Username); err != nil {
		return false, err
	}

	defer s.accounts.reset()
	query := fmt.Sprintf(`DELETE FROM users WHERE id = %d RETURNING id`, id)
	var deletedID int64
	queryRow := s.db.QueryRowContext
	if isPostgresSettings(s.db) {
		queryRow = postgresQueryRow(s.db)
	}
	if err := queryRow(ctx, query).Scan(&deletedID); err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// retireAPITokens switches off the Auth-Token API tokens created by username.
// A token keeps the name and the admin flag of its creator, so it would
// otherwise outlive the account or its admin rights. The tokens stay listed
// and an administrator can switch them back on.
func (s *UserService) retireAPITokens(ctx context.Context, username string) error {
	username = strings.TrimSpace(username)
	if username == "" {
		return nil
	}
	query := fmt.Sprintf(
		`UPDATE auth_token SET active = 0 WHERE lower(trim(creator_guid)) = lower('%s') AND active <> 0`,
		sqlvalidator.SafeString(username),
	)
	if _, err := s.db.ExecContext(ctx, query); err != nil {
		return fmt.Errorf("switch off API tokens of %q: %w", username, err)
	}
	return nil
}

// CheckPassword reports whether password is the current password of user.
func (s *UserService) CheckPassword(user *User, password string) bool {
	if user == nil || password == "" {
		return false
	}
	// Authenticate trims the password it is given, so accept the same form.
	return s.verifyPassword(password, user.PasswordHash) ||
		s.verifyPassword(strings.TrimSpace(password), user.PasswordHash)
}

// verifyPassword checks if password matches hash (bcrypt or legacy SHA-256 hex).
func (s *UserService) verifyPassword(password, hash string) bool {
	return passwordhash.Verify(password, hash)
}

// scanUserRow converts a single row to User struct.
func scanUserRow(row *sql.Row) (*User, error) {
	user, err := scanUser(row)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("user not found")
	}
	return user, err
}

func scanUserRows(rows *sql.Rows) (*User, error) {
	return scanUser(rows)
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanUser(sc rowScanner) (*User, error) {
	var (
		user         User
		email        sql.NullString
		fullName     sql.NullString
		password     sql.NullString
		isAdmin      sql.NullBool
		isActive     sql.NullBool
		createdAt    sql.NullTime
		updatedAt    sql.NullTime
		oauthIssuer  sql.NullString
		oauthSubject sql.NullString
		sessionEpoch sql.NullInt64
	)
	if err := sc.Scan(
		&user.ID, &user.Username, &password, &email, &fullName, &isAdmin, &isActive, &createdAt, &updatedAt,
		&oauthIssuer, &oauthSubject, &sessionEpoch,
	); err != nil {
		return nil, err
	}
	// NULL is a row written before the column existed, or by a path that
	// does not set it. It reads as 0, like the tokens issued back then.
	user.SessionEpoch = sessionEpoch.Int64
	if password.Valid {
		user.PasswordHash = password.String
	}
	if email.Valid {
		user.Email = email.String
	}
	if fullName.Valid {
		user.Name = fullName.String
	}
	if isAdmin.Valid {
		user.IsAdmin = isAdmin.Bool
	}
	// NULL is_active is treated as active (legacy rows / DuckDB nullable without DEFAULT).
	if isActive.Valid {
		user.IsActive = isActive.Bool
	} else {
		user.IsActive = true
	}
	if createdAt.Valid {
		user.CreatedAt = createdAt.Time
	}
	if updatedAt.Valid {
		user.UpdatedAt = updatedAt.Time
	}
	if oauthIssuer.Valid {
		user.OAuthIssuer = oauthIssuer.String
	}
	if oauthSubject.Valid {
		user.OAuthSubject = oauthSubject.String
	}
	return &user, nil
}

// NormalizeOAuthIssuer trims space and a single trailing slash so issuer
// strings from userinfo, the ID token, and config compare equal.
func NormalizeOAuthIssuer(issuer string) string {
	return strings.TrimRight(strings.TrimSpace(issuer), "/")
}

// GetUserByOAuth returns the user linked to this OIDC iss+sub pair.
func (s *UserService) GetUserByOAuth(ctx context.Context, issuer, subject string) (*User, error) {
	if s.db == nil {
		return nil, fmt.Errorf("settings db not available")
	}
	issuer = NormalizeOAuthIssuer(issuer)
	subject = strings.TrimSpace(subject)
	if issuer == "" || subject == "" {
		return nil, fmt.Errorf("user not found")
	}
	query := `
		SELECT ` + userSelectColumns + `
		FROM users
		WHERE oauth_issuer = ? AND oauth_subject = ?
		LIMIT 1`
	return scanUserRow(s.db.QueryRowContext(ctx, query, issuer, subject))
}

// SetOAuthIdentity stores or clears the OIDC binding. An empty issuer and
// subject clears it. An existing different binding on this user is replaced.
func (s *UserService) SetOAuthIdentity(ctx context.Context, id int64, issuer, subject string) error {
	return s.writeOAuthIdentity(ctx, id, issuer, subject, true)
}

// BindOAuthIdentity stores the binding only when this user has none, or
// already has this same pair. It does not replace a different identity.
func (s *UserService) BindOAuthIdentity(ctx context.Context, id int64, issuer, subject string) error {
	return s.writeOAuthIdentity(ctx, id, issuer, subject, false)
}

func (s *UserService) writeOAuthIdentity(ctx context.Context, id int64, issuer, subject string, overwrite bool) error {
	if s.db == nil {
		return fmt.Errorf("settings db not available")
	}
	issuer = NormalizeOAuthIssuer(issuer)
	subject = strings.TrimSpace(subject)
	if (issuer == "") != (subject == "") {
		return fmt.Errorf("oauth issuer and subject must both be set or both be empty")
	}
	if err := validateOAuthIdentityPart(issuer); err != nil {
		return err
	}
	if err := validateOAuthIdentityPart(subject); err != nil {
		return err
	}

	current, err := s.GetUserByID(ctx, id)
	if err != nil {
		return err
	}
	if !overwrite && strings.TrimSpace(current.OAuthSubject) != "" {
		same := current.OAuthSubject == subject && NormalizeOAuthIssuer(current.OAuthIssuer) == issuer
		if !same {
			return ErrOAuthIdentityAlreadySet
		}
	}
	if issuer != "" {
		other, err := s.GetUserByOAuth(ctx, issuer, subject)
		if err != nil && err.Error() != "user not found" {
			return err
		}
		if other != nil && other.ID != id {
			return ErrOAuthIdentityTaken
		}
	}

	// Removing or replacing a link ends the sessions that were signed in
	// through it. A first link leaves the sessions of the account alone.
	epoch := ""
	hadLink := strings.TrimSpace(current.OAuthSubject) != ""
	sameLink := current.OAuthSubject == subject && NormalizeOAuthIssuer(current.OAuthIssuer) == issuer
	if hadLink && !sameLink {
		epoch = ", " + bumpSessionEpoch
	}
	defer s.accounts.reset()

	var query string
	if issuer == "" {
		query = fmt.Sprintf(
			`UPDATE users SET oauth_issuer = NULL, oauth_subject = NULL, updated_at = current_timestamp%s WHERE id = %d RETURNING id`,
			epoch, id,
		)
	} else {
		query = fmt.Sprintf(
			`UPDATE users SET oauth_issuer = '%s', oauth_subject = '%s', updated_at = current_timestamp%s WHERE id = %d RETURNING id`,
			issuer, subject, epoch, id,
		)
	}
	queryRow := s.db.QueryRowContext
	if isPostgresSettings(s.db) {
		queryRow = postgresQueryRow(s.db)
	}
	var updatedID int64
	if err := queryRow(ctx, query).Scan(&updatedID); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("user not found")
		}
		return err
	}
	return nil
}

func validateOAuthIdentityPart(s string) error {
	if s == "" {
		return nil
	}
	if len(s) > 1000 {
		return fmt.Errorf("oauth issuer or subject is too long")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f || r == '\'' || r == '\\' {
			return fmt.Errorf("oauth issuer or subject contains unsupported characters")
		}
	}
	return nil
}

// escapeSQL escapes a string for SQL.
// Deprecated: use sqlvalidator.SafeString instead.
func escapeSQL(s string) string {
	return sqlvalidator.SafeString(s)
}

// escapeJSONData escapes a JSON/script blob for embedding in a DuckDB
// single-quoted SQL string. Unlike escapeSQL/SafeString it does NOT truncate,
// because fields_mapping and Lua scripts can exceed the SafeString length limit.
//
// DuckDB does not treat backslash as an escape inside '...' literals (only ”
// doubles a quote). GHSA-vxc3-v6h9-8856 recommended also doubling backslashes
// to match SafeString; that would store extra backslashes and corrupt JSON \n,
// \t, \uXXXX and Windows paths. Do not apply that change unless the parser
// starts interpreting \ as an escape. Prefer bound parameters (?) for new code.
func escapeJSONData(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 16)
	for _, r := range s {
		if r == 0 {
			continue
		}
		if r == '\'' {
			b.WriteString("''")
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// jsonDataParam prepares a JSON/script blob for a bound (?) parameter. It
// strips NUL and replaces invalid UTF-8 exactly like escapeJSONData, so
// stored values stay identical.
func jsonDataParam(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == 0 {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}
