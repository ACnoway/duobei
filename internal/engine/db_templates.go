package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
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
			ConsistentFlags:   []string{"--single-transaction", "--routines", "--triggers", "--set-gtid-purged=OFF"},
			DefaultHealthSQL:  "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE();",
		},
		{
			Engine:            DBEngineMariaDB,
			SupportedVersions: []string{"10.11", "11.4"},
			ExportBinary:      "mariadb-dump",
			ImportBinary:      "mariadb",
			ConsistentFlags:   []string{"--single-transaction", "--routines", "--triggers"},
			DefaultHealthSQL:  "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE();",
		},
		{
			Engine:            DBEnginePostgreSQL,
			SupportedVersions: []string{"15", "16", "17"},
			ExportBinary:      "pg_dump",
			ImportBinary:      "psql",
			ConsistentFlags:   []string{"--format=plain", "--no-owner", "--no-privileges"},
			DefaultHealthSQL:  "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public';",
		},
	}
}

// DBExportSpec defines a strictly structured, argument-array database dump specification.
type DBExportSpec struct {
	Engine         string        `json:"engine"` // mysql | mariadb | postgresql
	Host           string        `json:"host"`
	Port           int           `json:"port"`
	Username       string        `json:"username"`
	Password       string        `json:"-"` // Never serialized; passed only via isolated process env
	Database       string        `json:"database"`
	OutputFile     string        `json:"outputFile"`
	Timeout        time.Duration `json:"timeout"`
	BinaryOverride string        `json:"binaryOverride,omitempty"` // For testing or explicit pinned binary path
}

type DBExportResult struct {
	Engine       string `json:"engine"`
	Database     string `json:"database"`
	OutputFile   string `json:"outputFile"`
	Bytes        int64  `json:"bytes"`
	SHA256       string `json:"sha256"`
	CommandArgs  []string `json:"commandArgs"`
	DurationMs   int64  `json:"durationMs"`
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
	HealthQuery      string        `json:"healthQuery"`
	ExpectedContains string        `json:"expectedContains,omitempty"`
	Timeout          time.Duration `json:"timeout"`
	BinaryOverride   string        `json:"binaryOverride,omitempty"`
}

type DBImportVerifyResult struct {
	Engine        string `json:"engine"`
	TargetDB      string `json:"targetDatabase"`
	ImportOK      bool   `json:"importOk"`
	HealthPassed  bool   `json:"healthPassed"`
	HealthOutput  string `json:"healthOutput"`
	DurationMs    int64  `json:"durationMs"`
}

// BuildDBExportCommand constructs an argument-array command without any shell interpolation.
func BuildDBExportCommand(spec DBExportSpec) (bin string, args []string, env []string, err error) {
	if err := validateDBIdentifiers(spec.Host, spec.Username, spec.Database); err != nil {
		return "", nil, nil, err
	}
	if strings.TrimSpace(spec.OutputFile) == "" {
		return "", nil, nil, errors.New("outputFile is required")
	}

	switch spec.Engine {
	case DBEngineMySQL:
		bin = firstNonEmpty(spec.BinaryOverride, "mysqldump")
		port := spec.Port
		if port <= 0 {
			port = 3306
		}
		args = []string{
			"--single-transaction",
			"--routines",
			"--triggers",
			"--set-gtid-purged=OFF",
			"-h", spec.Host,
			"-P", strconv.Itoa(port),
			"-u", spec.Username,
			"--result-file=" + spec.OutputFile,
			spec.Database,
		}
		if spec.Password != "" {
			env = append(env, "MYSQL_PWD="+spec.Password)
		}

	case DBEngineMariaDB:
		bin = firstNonEmpty(spec.BinaryOverride, "mariadb-dump")
		port := spec.Port
		if port <= 0 {
			port = 3306
		}
		args = []string{
			"--single-transaction",
			"--routines",
			"--triggers",
			"-h", spec.Host,
			"-P", strconv.Itoa(port),
			"-u", spec.Username,
			"--result-file=" + spec.OutputFile,
			spec.Database,
		}
		if spec.Password != "" {
			env = append(env, "MYSQL_PWD="+spec.Password)
		}

	case DBEnginePostgreSQL:
		bin = firstNonEmpty(spec.BinaryOverride, "pg_dump")
		port := spec.Port
		if port <= 0 {
			port = 5432
		}
		args = []string{
			"--format=plain",
			"--no-owner",
			"--no-privileges",
			"-h", spec.Host,
			"-p", strconv.Itoa(port),
			"-U", spec.Username,
			"-d", spec.Database,
			"-f", spec.OutputFile,
		}
		if spec.Password != "" {
			env = append(env, "PGPASSWORD="+spec.Password)
		}

	default:
		return "", nil, nil, fmt.Errorf("%w: %s", ErrUnsupportedDBEngine, spec.Engine)
	}
	return bin, args, env, nil
}

// ExportDatabase executes a structured database export template. Any non-zero exit code,
// timeout, or empty output removes partial artifacts and returns ErrDBExportFailed to abort capture.
func ExportDatabase(ctx context.Context, spec DBExportSpec) (*DBExportResult, error) {
	bin, args, extraEnv, err := BuildDBExportCommand(spec)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(spec.OutputFile), 0o750); err != nil {
		return nil, err
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	cmd := exec.CommandContext(runCtx, bin, args...)
	cmd.Env = append(minimalSafeEnv(), extraEnv...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	setupProcessGroup(cmd)

	if err := cmd.Run(); err != nil {
		// Never leave partial dump behind so downstream capture cannot mistake it for valid output
		_ = os.Remove(spec.OutputFile)
		safeErr := Redact(strings.TrimSpace(stderr.String()), []string{spec.Password})
		return nil, fmt.Errorf("%w (%s): %v: %s", ErrDBExportFailed, spec.Engine, err, safeErr)
	}

	st, err := os.Stat(spec.OutputFile)
	if err != nil || st.Size() == 0 {
		_ = os.Remove(spec.OutputFile)
		return nil, fmt.Errorf("%w (%s): exported dump file is empty or missing", ErrDBExportFailed, spec.Engine)
	}

	sum, err := computeFileSHA256(spec.OutputFile)
	if err != nil {
		return nil, err
	}
	return &DBExportResult{
		Engine:      spec.Engine,
		Database:    spec.Database,
		OutputFile:  spec.OutputFile,
		Bytes:       st.Size(),
		SHA256:      sum,
		CommandArgs: append([]string{bin}, args...),
		DurationMs:  time.Since(start).Milliseconds(),
	}, nil
}

// ImportAndVerifyDatabase restores a dump into an isolated target database and runs
// a structured health assertion query.
func ImportAndVerifyDatabase(ctx context.Context, spec DBImportVerifySpec) (*DBImportVerifyResult, error) {
	if err := validateDBIdentifiers(spec.Host, spec.Username, spec.TargetDatabase); err != nil {
		return nil, err
	}
	if _, err := os.Stat(spec.DumpFile); err != nil {
		return nil, fmt.Errorf("dump file unreadable: %w", err)
	}
	timeout := spec.Timeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	start := time.Now()
	var (
		bin        string
		importArgs []string
		healthArgs []string
		extraEnv   []string
	)
	healthSQL := strings.TrimSpace(spec.HealthQuery)

	switch spec.Engine {
	case DBEngineMySQL, DBEngineMariaDB:
		defaultBin := "mysql"
		if spec.Engine == DBEngineMariaDB {
			defaultBin = "mariadb"
		}
		bin = firstNonEmpty(spec.BinaryOverride, defaultBin)
		port := spec.Port
		if port <= 0 {
			port = 3306
		}
		if healthSQL == "" {
			healthSQL = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = DATABASE();"
		}
		baseArgs := []string{"-h", spec.Host, "-P", strconv.Itoa(port), "-u", spec.Username, spec.TargetDatabase}
		importArgs = append([]string{}, baseArgs...)
		healthArgs = append(append([]string{}, baseArgs...), "-N", "-B", "-e", healthSQL)
		if spec.Password != "" {
			extraEnv = append(extraEnv, "MYSQL_PWD="+spec.Password)
		}

	case DBEnginePostgreSQL:
		bin = firstNonEmpty(spec.BinaryOverride, "psql")
		port := spec.Port
		if port <= 0 {
			port = 5432
		}
		if healthSQL == "" {
			healthSQL = "SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = 'public';"
		}
		importArgs = []string{"-v", "ON_ERROR_STOP=1", "-h", spec.Host, "-p", strconv.Itoa(port), "-U", spec.Username, "-d", spec.TargetDatabase, "-f", spec.DumpFile}
		healthArgs = []string{"-v", "ON_ERROR_STOP=1", "-t", "-A", "-h", spec.Host, "-p", strconv.Itoa(port), "-U", spec.Username, "-d", spec.TargetDatabase, "-c", healthSQL}
		if spec.Password != "" {
			extraEnv = append(extraEnv, "PGPASSWORD="+spec.Password)
		}

	default:
		return nil, fmt.Errorf("%w: %s", ErrUnsupportedDBEngine, spec.Engine)
	}

	// Step 1: Import dump
	impCmd := exec.CommandContext(runCtx, bin, importArgs...)
	impCmd.Env = append(minimalSafeEnv(), extraEnv...)
	if spec.Engine == DBEngineMySQL || spec.Engine == DBEngineMariaDB {
		f, err := os.Open(spec.DumpFile)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		impCmd.Stdin = f
	}
	var impStderr bytes.Buffer
	impCmd.Stderr = &impStderr
	setupProcessGroup(impCmd)
	if err := impCmd.Run(); err != nil {
		return nil, fmt.Errorf("database import failed (%s): %v: %s", spec.Engine, err, Redact(strings.TrimSpace(impStderr.String()), []string{spec.Password}))
	}

	// Step 2: Run health assertion query
	chkCmd := exec.CommandContext(runCtx, bin, healthArgs...)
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

func validateDBIdentifiers(host, user, dbName string) error {
	if strings.TrimSpace(host) == "" || strings.TrimSpace(user) == "" || strings.TrimSpace(dbName) == "" {
		return errors.New("host, username, and database are required")
	}
	for _, s := range []string{host, user, dbName} {
		if strings.ContainsAny(s, " \t\r\n;|&$`<>\"'") {
			return fmt.Errorf("invalid characters in database identifier %q", s)
		}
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
