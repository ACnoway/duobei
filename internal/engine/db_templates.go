package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	DBEngineMySQL      = "mysql"
	DBEngineMariaDB    = "mariadb"
	DBEnginePostgreSQL = "postgresql"
)

var (
	ErrUnsupportedDBEngine = errors.New("unsupported database template engine")
	ErrDBExportFailed      = errors.New("database export failed; capture aborted")
	ErrDBVerifyFailed      = errors.New("database restore health assertion failed")
)

// DBTemplateCompat documents supported database versions, tools, and verification strategies.
type DBTemplateCompat struct {
	Engine            string   `json:"engine"`
	SupportedVersions []string `json:"supportedVersions"`
	ExportBinary      string   `json:"exportBinary"`
	ImportBinary      string   `json:"importBinary"`
	HealthBinary      string   `json:"healthBinary"`
	ConsistentFlags   []string `json:"consistentFlags"`
	DefaultHealthSQL  string   `json:"defaultHealthSql"`
}

// SupportedDBTemplates returns the structured compatibility table for P5.03.
func SupportedDBTemplates() []DBTemplateCompat {
	return []DBTemplateCompat{
		{
			Engine:            DBEngineMySQL,
			SupportedVersions: []string{"8.0", "8.4"},
			ExportBinary:      "mysqldump",
			ImportBinary:      "mysql",
			HealthBinary:      "mysql",
			ConsistentFlags:   []string{"--single-transaction", "--routines", "--triggers", "--set-gtid-purged=OFF"},
			DefaultHealthSQL:  "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE();",
		},
		{
			Engine:            DBEngineMariaDB,
			SupportedVersions: []string{"10.11", "11.4"},
			ExportBinary:      "mariadb-dump",
			ImportBinary:      "mariadb",
			HealthBinary:      "mariadb",
			ConsistentFlags:   []string{"--single-transaction", "--routines", "--triggers"},
			DefaultHealthSQL:  "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE();",
		},
		{
			Engine:            DBEnginePostgreSQL,
			SupportedVersions: []string{"15", "16", "17"},
			ExportBinary:      "pg_dump",
			ImportBinary:      "pg_restore",
			HealthBinary:      "psql",
			ConsistentFlags:   []string{"--format=custom", "--no-owner", "--no-privileges"},
			DefaultHealthSQL:  "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public';",
		},
	}
}

// DBExportSpec defines a strictly structured, argument-array database dump specification.
type DBExportSpec struct {
	Engine     string        `json:"engine"` // mysql | mariadb | postgresql
	Host       string        `json:"host"`
	Port       int           `json:"port"`
	Username   string        `json:"username"`
	Password   string        `json:"-"` // Never serialized; passed only via isolated process env
	Database   string        `json:"database"`
	OutputFile string        `json:"outputFile"`
	Timeout    time.Duration `json:"timeout"`
}

type DBExportResult struct {
	Engine      string   `json:"engine"`
	Database    string   `json:"database"`
	OutputFile  string   `json:"outputFile"`
	Bytes       int64    `json:"bytes"`
	SHA256      string   `json:"sha256"`
	CommandArgs []string `json:"commandArgs"`
	DurationMs  int64    `json:"durationMs"`
}

// DBImportVerifySpec defines isolated restoration and post-import health assertion.
type DBImportVerifySpec struct {
	Engine           string        `json:"engine"`
	Host             string        `json:"host"`
	Port             int           `json:"port"`
	Username         string        `json:"username"`
	Password         string        `json:"-"`
	TargetDatabase   string        `json:"targetDatabase"`
	DumpFile         string        `json:"dumpFile"`
	ExpectedContains string        `json:"expectedContains,omitempty"`
	Timeout          time.Duration `json:"timeout"`
}

type DBImportVerifyResult struct {
	Engine       string `json:"engine"`
	TargetDB     string `json:"targetDatabase"`
	ImportOK     bool   `json:"importOk"`
	HealthPassed bool   `json:"healthPassed"`
	HealthOutput string `json:"healthOutput"`
	DurationMs   int64  `json:"durationMs"`
}

// dbConnection only emits connection flags; the tool, operation and SQL come
// from the server's compatibility table, never the request.
func dbConnection(engine, host string, port int, user, password, database string) (DBTemplateCompat, []string, []string, error) {
	if err := validateDBIdentifiers(host, user, database); err != nil {
		return DBTemplateCompat{}, nil, nil, err
	}
	if port < 0 || port > 65535 {
		return DBTemplateCompat{}, nil, nil, errors.New("invalid database port")
	}
	for _, tmpl := range SupportedDBTemplates() {
		if tmpl.Engine != engine {
			continue
		}
		var args, env []string
		if engine == DBEnginePostgreSQL {
			if port == 0 {
				port = 5432
			}
			args = []string{"-w", "-h", host, "-p", strconv.Itoa(port), "-U", user, "-d", database}
			if password != "" {
				env = []string{"PGPASSWORD=" + password}
			}
		} else {
			if port == 0 {
				port = 3306
			}
			args = []string{"--no-defaults", "-h", host, "-P", strconv.Itoa(port), "-u", user}
			if password != "" {
				env = []string{"MYSQL_PWD=" + password}
			}
		}
		return tmpl, args, env, nil
	}
	return DBTemplateCompat{}, nil, nil, fmt.Errorf("%w: %s", ErrUnsupportedDBEngine, engine)
}

// BuildDBExportCommand constructs a fixed command that writes only to stdout.
func BuildDBExportCommand(spec DBExportSpec) (bin string, args []string, env []string, err error) {
	if strings.TrimSpace(spec.OutputFile) == "" {
		return "", nil, nil, errors.New("outputFile is required")
	}
	tmpl, args, env, err := dbConnection(spec.Engine, spec.Host, spec.Port, spec.Username, spec.Password, spec.Database)
	if err != nil {
		return "", nil, nil, err
	}
	args = append(args, tmpl.ConsistentFlags...)
	if spec.Engine != DBEnginePostgreSQL {
		args = append(args, spec.Database)
	}
	return tmpl.ExportBinary, args, env, nil
}

// ExportDatabase executes a structured database export template. Any non-zero exit code,
// timeout, or empty output removes partial artifacts and returns ErrDBExportFailed to abort capture.
func ExportDatabase(ctx context.Context, spec DBExportSpec) (*DBExportResult, error) {
	bin, args, extraEnv, err := BuildDBExportCommand(spec)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(spec.OutputFile); err == nil {
		return nil, fmt.Errorf("%w: output file already exists", ErrDBExportFailed)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	dir := filepath.Dir(spec.OutputFile)
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	// Only remove the private temporary file. Publish without replacing even
	// if another export has created the requested destination in the meantime.
	tmp, err := os.CreateTemp(dir, ".duobei-dump-*")
	if err != nil {
		return nil, err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Env = append(minimalSafeEnv(), extraEnv...)
	cmd.Stdout = io.MultiWriter(tmp, h)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	setupProcessGroup(cmd)

	runErr := cmd.Run()
	st, statErr := tmp.Stat()
	closeErr := tmp.Close()
	if runErr != nil {
		safeErr := Redact(strings.TrimSpace(stderr.String()), []string{spec.Password})
		return nil, fmt.Errorf("%w (%s): %v: %s", ErrDBExportFailed, spec.Engine, runErr, safeErr)
	}
	if err := errors.Join(statErr, closeErr, runCtx.Err()); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDBExportFailed, err)
	}
	if st.Size() == 0 {
		return nil, fmt.Errorf("%w (%s): exported dump file is empty", ErrDBExportFailed, spec.Engine)
	}
	if err := os.Link(tmp.Name(), spec.OutputFile); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrDBExportFailed, err)
	}
	return &DBExportResult{
		Engine:      spec.Engine,
		Database:    spec.Database,
		OutputFile:  spec.OutputFile,
		Bytes:       st.Size(),
		SHA256:      hex.EncodeToString(h.Sum(nil)),
		CommandArgs: append([]string{bin}, args...),
		DurationMs:  time.Since(start).Milliseconds(),
	}, nil
}

// ImportAndVerifyDatabase restores a dump into an isolated target database and runs
// a structured health assertion query.
func ImportAndVerifyDatabase(ctx context.Context, spec DBImportVerifySpec) (*DBImportVerifyResult, error) {
	tmpl, conn, extraEnv, err := dbConnection(spec.Engine, spec.Host, spec.Port, spec.Username, spec.Password, spec.TargetDatabase)
	if err != nil {
		return nil, err
	}
	st, err := os.Lstat(spec.DumpFile)
	if err != nil {
		return nil, fmt.Errorf("dump file unreadable: %w", err)
	}
	if !st.Mode().IsRegular() || st.Size() == 0 {
		return nil, errors.New("dump file must be a nonempty regular file")
	}
	f, err := os.Open(spec.DumpFile)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(st, opened) {
		return nil, errors.New("dump file changed while opening")
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	var importArgs, healthArgs []string
	if spec.Engine == DBEnginePostgreSQL {
		// Never feed dump contents to the psql client command interpreter.
		importArgs = append(append([]string{}, conn...), "--format=custom", "--no-owner", "--no-privileges", "--exit-on-error")
		healthArgs = append(conn, "-X", "-v", "ON_ERROR_STOP=1", "-t", "-A", "-c", tmpl.DefaultHealthSQL)
	} else {
		// In noninteractive binary mode the client does not execute shell or
		// source directives from the dump. Disable local file uploads as well.
		conn = append(conn, "--local-infile=0")
		importArgs = append(append([]string{}, conn...), "--binary-mode", spec.TargetDatabase)
		healthArgs = append(conn, "-N", "-B", "-e", tmpl.DefaultHealthSQL, spec.TargetDatabase)
	}

	// Step 1: Import dump
	impCmd := exec.CommandContext(runCtx, tmpl.ImportBinary, importArgs...)
	impCmd.Env = append(minimalSafeEnv(), extraEnv...)
	impCmd.Stdin = f
	setupProcessGroup(impCmd)
	if err := impCmd.Run(); err != nil {
		// Client diagnostics may contain arbitrary fragments of the input file.
		return nil, fmt.Errorf("database import failed (%s): %w", spec.Engine, err)
	}

	// Step 2: Run health assertion query
	chkCmd := exec.CommandContext(runCtx, tmpl.HealthBinary, healthArgs...)
	chkCmd.Env = append(minimalSafeEnv(), extraEnv...)
	var outBuf, errBuf bytes.Buffer
	chkCmd.Stdout = &outBuf
	chkCmd.Stderr = &errBuf
	setupProcessGroup(chkCmd)
	if err := chkCmd.Run(); err != nil {
		return nil, fmt.Errorf("%w: %v: %s", ErrDBVerifyFailed, err, Redact(strings.TrimSpace(errBuf.String()), []string{spec.Password}))
	}

	outStr := strings.TrimSpace(outBuf.String())
	passed := outStr != ""
	if spec.ExpectedContains != "" {
		passed = strings.Contains(outStr, spec.ExpectedContains)
	}
	res := &DBImportVerifyResult{
		Engine:       spec.Engine,
		TargetDB:     spec.TargetDatabase,
		ImportOK:     true,
		HealthPassed: passed,
		HealthOutput: outStr,
		DurationMs:   time.Since(start).Milliseconds(),
	}
	if !passed {
		return res, fmt.Errorf("%w: output %q did not match expected %q", ErrDBVerifyFailed, outStr, spec.ExpectedContains)
	}
	return res, nil
}

var (
	dbHostPattern       = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,252}$`)
	dbIdentifierPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
)

func validateDBIdentifiers(host, user, dbName string) error {
	if !dbHostPattern.MatchString(host) && net.ParseIP(host) == nil {
		return errors.New("invalid database host")
	}
	if !dbIdentifierPattern.MatchString(user) || !dbIdentifierPattern.MatchString(dbName) {
		return errors.New("invalid database username or database name")
	}
	return nil
}

func minimalSafeEnv() []string {
	pathVal := os.Getenv("PATH")
	if pathVal == "" {
		pathVal = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	}
	return []string{
		"PATH=" + pathVal,
		"LC_ALL=C",
		"LANG=C",
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func computeFileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
