package cli

import (
	"bytes"
	"os"
	"slices"
	"strings"
	"testing"

	"go.uber.org/zap/zaptest"

	"github.com/n6k-io/n6kd/engine"
)

func runAuth(t *testing.T, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	cmd := newAuthCmd()
	cmd.SetArgs(args)
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	err := cmd.ExecuteContext(t.Context())
	return out.String(), err
}

func persistentSecrets(t *testing.T) []string {
	t.Helper()
	db, err := engine.OpenClient(t.Context(), zaptest.NewLogger(t).Sugar())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(t.Context(), "SELECT name FROM duckdb_secrets() WHERE persistent ORDER BY name")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		names = append(names, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return names
}

func TestAuthLogoutArgs(t *testing.T) {
	for _, args := range [][]string{{"logout"}, {"logout", "h:1", "--all"}} {
		if _, err := runAuth(t, args...); err == nil || !strings.Contains(err.Error(), "exactly one") {
			t.Errorf("%v: got %v", args, err)
		}
	}
}

func TestAuthLogout(t *testing.T) {
	if os.Getenv(engine.ExtensionDirEnv) == "" {
		t.Skipf("%s not set", engine.ExtensionDirEnv)
	}
	t.Setenv("HOME", t.TempDir())

	for _, server := range []string{"ws://h:1/ws", "ws://h:2/ws"} {
		if out, err := runAuth(t, "login", "--server", server, "--api-key", "k"); err != nil {
			t.Fatalf("login %s: %v: %s", server, err, out)
		}
	}
	db, err := engine.OpenClient(t.Context(), zaptest.NewLogger(t).Sugar())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), "CREATE PERSISTENT SECRET mine (TYPE n6k, TOKEN 't', SCOPE 'h:3')"); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()

	if out, err := runAuth(t, "logout", "h:1"); err != nil || !strings.Contains(out, "dropped n6kd_h_1") {
		t.Fatalf("logout h:1: %v: %s", err, out)
	}
	if got, want := persistentSecrets(t), []string{"mine", "n6kd_h_2"}; !slices.Equal(got, want) {
		t.Errorf("after logout h:1: got %v, want %v", got, want)
	}

	if _, err := runAuth(t, "logout", "h:1"); err == nil || !strings.Contains(err.Error(), "no login stored for h:1") {
		t.Errorf("second logout h:1: got %v", err)
	}

	if out, err := runAuth(t, "logout", "--all"); err != nil || !strings.Contains(out, "dropped n6kd_h_2") {
		t.Fatalf("logout --all: %v: %s", err, out)
	}
	if got, want := persistentSecrets(t), []string{"mine"}; !slices.Equal(got, want) {
		t.Errorf("after logout --all: got %v, want %v", got, want)
	}

	if out, err := runAuth(t, "logout", "--all"); err != nil || !strings.Contains(out, "no logins stored") {
		t.Errorf("second logout --all: %v: %s", err, out)
	}
}
