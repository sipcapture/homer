package services

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// linkExpiryZoneEnv marks the re-executed test process that runs the checks
// under the timezone named in TZ.
const linkExpiryZoneEnv = "HOMER_TEST_LINK_EXPIRY_ZONE"

// Share links and transaction view links store their expiry as a UTC wall
// clock. Comparing it with the database's now() read it in the timezone of the
// coordinator host, so west of UTC an expired link kept working for the length
// of the offset, and east of UTC a link died that much early.
func TestLinkExpiryIgnoresLocalTimezone(t *testing.T) {
	inEachTimezone(t, func(t *testing.T) *sql.DB {
		db, err := OpenSettingsDB(filepath.Join(t.TempDir(), "settings.duckdb"))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		if err := EnsureSettingsSchema(db); err != nil {
			t.Fatal(err)
		}
		return db
	})
}

func TestPostgresLinkExpiryIgnoresLocalTimezone(t *testing.T) {
	if os.Getenv("HOMER_TEST_POSTGRES_DSN") == "" {
		t.Skip("set HOMER_TEST_POSTGRES_DSN for PostgreSQL integration tests")
	}
	inEachTimezone(t, openPostgresSettingsForTest)
}

// inEachTimezone re-executes the calling test once per timezone, because the
// database engines read the zone from the environment when they start.
func inEachTimezone(t *testing.T, open func(*testing.T) *sql.DB) {
	t.Helper()
	if os.Getenv(linkExpiryZoneEnv) != "" {
		checkLinkExpiry(t, open(t))
		return
	}
	for _, zone := range []string{"UTC", "Asia/Tokyo", "America/Los_Angeles"} {
		t.Run(zone, func(t *testing.T) {
			cmd := exec.Command(os.Args[0], "-test.run=^"+t.Name()[:strings.IndexByte(t.Name(), '/')]+"$", "-test.count=1")
			cmd.Env = append(os.Environ(), "TZ="+zone, linkExpiryZoneEnv+"="+zone)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v\n%s", err, out)
			}
		})
	}
}

func checkLinkExpiry(t *testing.T, db *sql.DB) {
	t.Helper()
	ctx := context.Background()
	expired := time.Now().UTC().Add(-30 * time.Minute)
	staleID := strings.Repeat("ab", 16)

	share := NewShareExportService(db)
	live, err := share.Create(ctx, "alice", []byte(`{"n":1}`), 30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := share.GetPayload(ctx, live); err != nil {
		t.Errorf("share link with 30 minutes left: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO export_share_links (id, owner_username, payload, expires_at) VALUES (?, ?, ?, ?)`,
		staleID, "alice", `{"n":2}`, expired); err != nil {
		t.Fatal(err)
	}
	if _, err := share.GetPayload(ctx, staleID); err == nil {
		t.Error("share link that expired 30 minutes ago is still served")
	}

	view := NewTransactionViewTokenService(db)
	token, err := view.Create(ctx, "alice", []byte(`{"n":3}`), 30*time.Minute, 3)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := view.ConsumePayload(ctx, token); err != nil {
		t.Errorf("view link with 30 minutes left: %v", err)
	}
	if _, err := db.ExecContext(ctx,
		`INSERT INTO transaction_view_tokens (id, owner_username, payload, expires_at, max_opens, open_count) VALUES (?, ?, ?, ?, 3, 0)`,
		staleID, "alice", `{"n":4}`, expired); err != nil {
		t.Fatal(err)
	}
	if _, err := view.ConsumePayload(ctx, staleID); err == nil {
		t.Error("view link that expired 30 minutes ago is still served")
	}
}
