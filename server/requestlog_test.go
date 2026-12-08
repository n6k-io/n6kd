package server

import (
	"database/sql"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"go.uber.org/zap/zaptest/observer"

	"github.com/n6k-io/n6kd/auth"
	"github.com/n6k-io/n6kd/auth/authtest"
	"github.com/n6k-io/n6kd/engine"
	"github.com/n6k-io/n6kd/perms"
)

func TestRequestLine(t *testing.T) {
	rows := int64(1204)
	for _, tc := range []struct {
		sub  string
		ev   requestEvent
		want string
	}{
		{
			"alice",
			requestEvent{Kind: "statement", Catalog: "warehouse", Verb: "SELECT", Tables: []string{"sales.orders", "sales.items"}, DurationMs: 42, Rows: &rows, Outcome: "ok"},
			`alice warehouse SELECT sales.orders, sales.items → ok 1204 rows in 42ms`,
		},
		{
			"alice",
			requestEvent{Kind: "statement", Catalog: "app", Verb: "CREATE", Tables: []string{"main.t"}, DurationMs: 1, Outcome: "ok"},
			`alice app CREATE main.t → ok in 1ms`,
		},
		{
			"bob",
			requestEvent{Kind: "statement", Catalog: "app", Verb: "DELETE", Tables: []string{"main.t"}, DurationMs: 3, Outcome: "error", ErrorType: "PermissionException", ErrorMsg: "no delete"},
			`bob app DELETE main.t → PermissionException in 3ms: no delete`,
		},
		{
			"bob",
			requestEvent{Kind: "link", Catalog: "app", Link: 3, Statements: 2, Bytes: 90214, DurationMs: 50, Outcome: "commit"},
			`bob app transaction 3 (2 statements) → commit 88.1 kB in 50ms`,
		},
		{
			"",
			requestEvent{Kind: "request", Op: "TABLE_SCHEMA", Catalog: "app", Target: "main.users", Bytes: 300, Outcome: "ok"},
			`app TABLE_SCHEMA main.users → ok 300 B in 0s`,
		},
		{
			"bob",
			requestEvent{Kind: "request", Op: "QUERY", Catalog: "app", DurationMs: 5, Outcome: "cancelled", EndedBy: "client"},
			`bob app QUERY → cancelled by client in 5ms`,
		},
	} {
		if got := requestLine(tc.sub, tc.ev); got != tc.want {
			t.Errorf("got  %s\nwant %s", got, tc.want)
		}
	}
}

func TestRequestsAreLoggedWithSub(t *testing.T) {
	if os.Getenv(engine.ExtensionDirEnv) == "" {
		t.Skipf("%s not set", engine.ExtensionDirEnv)
	}
	issuer := authtest.NewIssuer(t)
	verifier, err := auth.NewOIDC(t.Context(), issuer.URL, "n6kd")
	if err != nil {
		t.Fatal(err)
	}
	schemaPath := filepath.Join(t.TempDir(), "schema.sql")
	if err := os.WriteFile(schemaPath, []byte(`
ATTACH ':memory:' AS app;
CREATE TABLE app.main.orders (id INTEGER PRIMARY KEY, owner VARCHAR);
INSERT INTO app.main.orders VALUES (1, 'alice'), (2, 'bob');
`), 0o600); err != nil {
		t.Fatal(err)
	}
	rules, err := perms.Parse([]byte(`
catalogs:
  app:
    tables:
      main.orders:
        select: true
`))
	if err != nil {
		t.Fatal(err)
	}
	core, logs := observer.New(zap.DebugLevel)
	log := zap.New(core).Sugar()
	eng, err := engine.Open(t.Context(),
		engine.Options{Boot: []engine.Step{{Path: schemaPath}}, Perms: rules, Verifier: verifier}, log)
	if err != nil {
		t.Fatalf("open engine: %v", err)
	}
	t.Cleanup(func() {
		if err := eng.Close(); err != nil {
			t.Errorf("close engine: %v", err)
		}
	})
	srv := httptest.NewServer(newRouter(Config{}, eng, log))
	t.Cleanup(srv.Close)

	db, err := sql.Open("duckdb", "?allow_unsigned_extensions=true")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	loadClientExtension(t, db)
	token := issuer.Token(t, "n6kd", map[string]any{"sub": "u-123", "preferred_username": "alice"})
	if _, err := db.ExecContext(t.Context(), fmt.Sprintf("ATTACH 'n6k://%s' AS app (TYPE n6k, TOKEN '%s')",
		strings.TrimPrefix(srv.URL, "http://"), token)); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRowContext(t.Context(), `SELECT count(*) FROM app.main.orders`).Scan(&n); err != nil {
		t.Fatal(err)
	}

	waitForLog(t, logs, zapcore.InfoLevel, `authenticated as sub="u-123" preferred_username="alice"`)
	waitForLog(t, logs, zapcore.DebugLevel, "u-123 app TABLE_SCHEMA main.orders → ok ")
	waitForLog(t, logs, zapcore.InfoLevel, "u-123 app SELECT main.orders → ok ")
}

func waitForLog(t *testing.T, logs *observer.ObservedLogs, level zapcore.Level, snippet string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		for _, e := range logs.FilterMessageSnippet(snippet).All() {
			if e.Level == level {
				return
			}
		}
		if time.Now().After(deadline) {
			for _, e := range logs.All() {
				t.Logf("%s [%s] %s", e.Level, e.LoggerName, e.Message)
			}
			t.Fatalf("no %s log containing %q", level, snippet)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
