package cli

import (
	"database/sql"
	"fmt"
	"slices"

	"github.com/spf13/cobra"

	"github.com/n6k-io/n6kd/internal/sqlquote"
)

func logoutServer(cmd *cobra.Command, db *sql.DB, target string) error {
	scope, _, err := protectedResourceURL(target)
	if err != nil {
		return err
	}
	safe := unsafeSecretChars.ReplaceAllString(scope, "_")
	stored, err := storedLogins(cmd, db)
	if err != nil {
		return err
	}
	names := slices.DeleteFunc(stored, func(name string) bool {
		return name != "n6kd_login_"+safe && name != "n6kd_"+safe
	})
	if len(names) == 0 {
		return fmt.Errorf("no login stored for %s", scope)
	}
	return dropSecrets(cmd, db, names)
}

func logoutAll(cmd *cobra.Command, db *sql.DB) error {
	names, err := storedLogins(cmd, db)
	if err != nil {
		return err
	}
	if len(names) == 0 {
		_, err := fmt.Fprintln(cmd.ErrOrStderr(), "no logins stored")
		return err
	}
	return dropSecrets(cmd, db, names)
}

func storedLogins(cmd *cobra.Command, db *sql.DB) ([]string, error) {
	rows, err := db.QueryContext(cmd.Context(),
		`SELECT name FROM duckdb_secrets()
		WHERE persistent AND type IN ('n6k', 'n6k_refresh') AND name LIKE 'n6kd\_%' ESCAPE '\'
		ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list stored logins: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var names []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, rows.Err()
}

func dropSecrets(cmd *cobra.Command, db *sql.DB, names []string) error {
	for _, name := range names {
		if _, err := db.ExecContext(cmd.Context(), "DROP PERSISTENT SECRET "+sqlquote.Ident(name)); err != nil {
			return fmt.Errorf("drop %s: %w", name, err)
		}
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "signed out: dropped %s\n", name); err != nil {
			return err
		}
	}
	return nil
}
