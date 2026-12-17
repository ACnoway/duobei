package engine

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestDBTemplateFixedToolsAndArguments(t *testing.T) {
	for engine, want := range map[string]string{DBEngineMySQL: "mysqldump", DBEngineMariaDB: "mariadb-dump", DBEnginePostgreSQL: "pg_dump"} {
		spec := DBExportSpec{Engine: engine, Host: "::1", Username: "backup_user", Database: "app-db", Password: "dummy password", OutputFile: filepath.Join(t.TempDir(), "out")}
		bin, args, env, err := BuildDBExportCommand(spec)
		if err != nil || bin != want || !slices.Contains(args, spec.Database) {
			t.Fatalf("%s: unexpected export command: %q %q, %v", engine, bin, args, err)
		}
		argv := strings.Join(args, " ")
		if strings.Contains(argv, spec.OutputFile) || strings.Contains(argv, spec.Password) || len(env) != 1 {
			t.Fatalf("%s: path and password must stay out of argv", engine)
		}
		if engine == DBEnginePostgreSQL && !slices.Contains(args, "--format=custom") {
			t.Error("expected PostgreSQL archive for pg_restore")
		}
	}
}

func TestDBTemplateConnectionValidation(t *testing.T) {
	for _, invalid := range []string{"", "-name", "name=other", "two words", "bad\nname", "a/b", "a,b", "a\\b"} {
		if validateDBIdentifiers(invalid, "user", "db") == nil || validateDBIdentifiers("localhost", invalid, "db") == nil || validateDBIdentifiers("localhost", "user", invalid) == nil {
			t.Errorf("accepted invalid connection value %q", invalid)
		}
	}
	for _, port := range []int{-1, 65536} {
		if _, _, _, err := dbConnection(DBEngineMySQL, "localhost", port, "user", "", "db"); err == nil {
			t.Errorf("accepted invalid port %d", port)
		}
	}
}

func TestDBExportFailurePreservesExistingFiles(t *testing.T) {
	// No external tools should be needed, including for the failed export.
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	spec := DBExportSpec{Engine: DBEnginePostgreSQL, Host: "localhost", Username: "backup", Database: "app", OutputFile: filepath.Join(dir, "existing")}
	if err := os.WriteFile(spec.OutputFile, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := ExportDatabase(t.Context(), spec); !errors.Is(err, ErrDBExportFailed) {
		t.Fatalf("expected export rejection, got %v", err)
	}
	if got, err := os.ReadFile(spec.OutputFile); err != nil || string(got) != "keep" {
		t.Fatalf("existing file changed: %q, %v", got, err)
	}
	spec.OutputFile = filepath.Join(dir, "new")
	if _, err := ExportDatabase(t.Context(), spec); !errors.Is(err, ErrDBExportFailed) {
		t.Fatalf("expected missing tool to abort export, got %v", err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 || entries[0].Name() != "existing" {
		t.Fatalf("unexpected artifacts after failed export: %v, %v", entries, err)
	}
}
