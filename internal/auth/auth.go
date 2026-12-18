package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/argon2"

	"github.com/ACnoway/duobei/internal/store"
)

var (
	ErrAlreadyInitialized = errors.New("admin already initialized")
	ErrInvalidSetupToken  = errors.New("invalid setup token")
	ErrSetupTransaction   = errors.New("setup transaction failed")
	ErrInvalidCredentials = errors.New("invalid login or password")
	ErrUnauthenticated    = errors.New("unauthenticated")
	ErrForbidden          = errors.New("forbidden")
)

const SessionTTL = 24 * time.Hour

type Session struct {
	TokenHash  string
	UserID     string
	Login      string
	CSRFToken  string
	ExpiresAt  int64
	LastAuthAt int64
}

type Service struct {
	db             *store.DB
	setupTokenFile string

	mu         sync.RWMutex
	setupToken string
}

func NewService(db *store.DB, setupTokenFile string) *Service {
	return &Service{
		db:             db,
		setupTokenFile: setupTokenFile,
	}
}

// EnsureSetupToken generates a one-time setup token if no admin user exists yet.
func (s *Service) EnsureSetupToken(ctx context.Context) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	initialized, err := s.IsInitialized(ctx)
	if err != nil {
		return "", false, err
	}
	if initialized {
		return "", false, nil
	}

	if s.setupToken != "" {
		return s.setupToken, true, nil
	}

	if s.setupTokenFile != "" {
		info, err := os.Lstat(s.setupTokenFile)
		if err == nil {
			if !info.Mode().IsRegular() {
				return "", false, errors.New("setup token must be a regular file")
			}
			raw, err := os.ReadFile(s.setupTokenFile)
			if err != nil {
				return "", false, err
			}
			tok := strings.TrimSpace(string(raw))
			if len(tok) < 16 {
				return "", false, errors.New("invalid setup token file")
			}
			s.setupToken = tok
			return tok, true, nil
		}
		if !os.IsNotExist(err) {
			return "", false, err
		}
	}

	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", false, err
	}
	tok := hex.EncodeToString(buf)
	if s.setupTokenFile != "" {
		if err := os.MkdirAll(filepath.Dir(s.setupTokenFile), 0o700); err != nil {
			return "", false, err
		}
		f, err := os.OpenFile(s.setupTokenFile, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return "", false, err
		}
		_, writeErr := f.WriteString(tok + "\n")
		if err := errors.Join(writeErr, f.Close()); err != nil {
			_ = os.Remove(s.setupTokenFile)
			return "", false, err
		}
	}
	s.setupToken = tok
	return tok, true, nil
}

func (s *Service) IsInitialized(ctx context.Context) (bool, error) {
	var count int
	if err := s.db.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

// SetupAdmin creates only the administrator. HTTP setup must use SetupAdminWith
// to commit the initial administrator and Vault metadata together.
func (s *Service) SetupAdmin(ctx context.Context, setupToken, login, password, requestID string) (*store.User, error) {
	return s.SetupAdminWith(ctx, setupToken, login, password, requestID, s.db.WithTx)
}

// SetupAdminWith checks the one-time token before invoking initialize. The latter
// must call insertAdmin synchronously and return nil only after committing its transaction.
func (s *Service) SetupAdminWith(ctx context.Context, setupToken, login, password, requestID string, initialize func(context.Context, func(*sql.Tx) error) error) (*store.User, error) {
	login = strings.TrimSpace(login)
	if len(login) < 3 {
		return nil, errors.New("login must be at least 3 characters")
	}
	if len(password) < 8 {
		return nil, errors.New("password must be at least 8 characters")
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	expected := s.setupToken
	if expected == "" {
		if initialized, err := s.IsInitialized(ctx); err != nil {
			return nil, err
		} else if initialized {
			return nil, ErrAlreadyInitialized
		}
	}
	if expected == "" || subtle.ConstantTimeCompare([]byte(strings.TrimSpace(setupToken)), []byte(expected)) != 1 {
		_ = s.db.RecordAudit(ctx, "anonymous", "auth.setup", "system", "deny:invalid_setup_token", requestID)
		return nil, ErrInvalidSetupToken
	}

	hash, err := HashPassword(password)
	if err != nil {
		return nil, err
	}
	user := &store.User{ID: store.NewID("usr"), Login: login, CreatedAt: store.NowMillis()}
	inserted := false
	err = initialize(ctx, func(tx *sql.Tx) error {
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM users`).Scan(&count); err != nil {
			return err
		}
		if count > 0 {
			return ErrAlreadyInitialized
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO users(id, login, password_hash, disabled, created_at) VALUES(?,?,?,0,?)
		`, user.ID, user.Login, hash, user.CreatedAt)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil || n != 1 {
			return ErrSetupTransaction
		}
		inserted = true
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSetupTransaction, err)
	}
	if !inserted {
		return nil, ErrSetupTransaction
	}

	// Clean up setup token file once consumed.
	s.setupToken = ""
	if s.setupTokenFile != "" {
		_ = os.Remove(s.setupTokenFile)
	}
	_ = s.db.RecordAudit(ctx, user.ID, "auth.setup", user.ID, "allow", requestID)
	return user, nil
}

// Unknown and disabled accounts spend the same Argon2id budget as a wrong
// password. The dummy digest is never accepted as a credential.
const dummyHash = "$argon2id$v=19$m=65536,t=3,p=4$AAAAAAAAAAAAAAAAAAAAAA$AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"

// Login verifies credentials and creates a new session. Returns raw session token + Session record.
func (s *Service) Login(ctx context.Context, login, password, requestID string) (string, *Session, error) {
	var u store.User
	var disabled int
	err := s.db.SQL.QueryRowContext(ctx, `
		SELECT id, login, password_hash, disabled, created_at FROM users WHERE login=?
	`, strings.TrimSpace(login)).Scan(&u.ID, &u.Login, &u.PasswordHash, &disabled, &u.CreatedAt)
	missing := errors.Is(err, sql.ErrNoRows)
	if err != nil && !missing {
		return "", nil, err
	}
	if missing || disabled != 0 {
		u.PasswordHash = dummyHash
	}
	if !VerifyPassword(password, u.PasswordHash) || missing || disabled != 0 {
		_ = s.db.RecordAudit(ctx, "anonymous", "auth.login", "system", "deny:invalid_credentials", requestID)
		return "", nil, ErrInvalidCredentials
	}

	rawToken, err := randomHex(32)
	if err != nil {
		return "", nil, err
	}
	csrfToken, err := randomHex(24)
	if err != nil {
		return "", nil, err
	}
	tokenHash := HashToken(rawToken)
	now := store.NowMillis()
	expires := now + SessionTTL.Milliseconds()

	_, err = s.db.SQL.ExecContext(ctx, `
		INSERT INTO sessions(token_hash, user_id, csrf_token, created_at, expires_at, last_auth_at)
		VALUES(?,?,?,?,?,?)
	`, tokenHash, u.ID, csrfToken, now, expires, now)
	if err != nil {
		return "", nil, err
	}
	_ = s.db.RecordAudit(ctx, u.ID, "auth.login", u.ID, "allow", requestID)
	return rawToken, &Session{
		TokenHash:  tokenHash,
		UserID:     u.ID,
		Login:      u.Login,
		CSRFToken:  csrfToken,
		ExpiresAt:  expires,
		LastAuthAt: now,
	}, nil
}

// Authenticate validates a raw session token.
func (s *Service) Authenticate(ctx context.Context, rawToken string) (*Session, error) {
	if rawToken == "" {
		return nil, ErrUnauthenticated
	}
	hash := HashToken(rawToken)
	var sess Session
	var revoked sql.NullInt64
	var disabled int
	err := s.db.SQL.QueryRowContext(ctx, `
		SELECT s.token_hash, s.user_id, u.login, s.csrf_token, s.expires_at, s.last_auth_at, s.revoked_at, u.disabled
		FROM sessions s
		JOIN users u ON u.id = s.user_id
		WHERE s.token_hash = ?
	`, hash).Scan(&sess.TokenHash, &sess.UserID, &sess.Login, &sess.CSRFToken, &sess.ExpiresAt, &sess.LastAuthAt, &revoked, &disabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrUnauthenticated
	}
	if err != nil {
		return nil, err
	}
	if revoked.Valid || disabled != 0 || sess.ExpiresAt < store.NowMillis() {
		return nil, ErrUnauthenticated
	}
	return &sess, nil
}

// Logout revokes the current session.
func (s *Service) Logout(ctx context.Context, tokenHash, userID, requestID string) error {
	_, err := s.db.SQL.ExecContext(ctx, `UPDATE sessions SET revoked_at=? WHERE token_hash=?`, store.NowMillis(), tokenHash)
	_ = s.db.RecordAudit(ctx, userID, "auth.logout", userID, "allow", requestID)
	return err
}

// AuthorizeResource verifies ownership (extensible to RBAC/resource_grants in future phases) and records denials.
func (s *Service) AuthorizeResource(ctx context.Context, actorID, action, resourceID, ownerID, requestID string) error {
	if actorID == "" || ownerID == "" || actorID != ownerID {
		_ = s.db.RecordAudit(ctx, actorID, action, resourceID, "deny:unauthorized", requestID)
		return ErrForbidden
	}
	return nil
}

func HashPassword(password string) (string, error) {
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	const (
		t   = uint32(3)
		mem = uint32(64 * 1024)
		p   = uint8(4)
	)
	hash := argon2.IDKey([]byte(password), salt, t, mem, p, 32)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s",
		argon2.Version, mem, t, p,
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(hash),
	), nil
}

func VerifyPassword(password, encoded string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" || parts[2] != "v=19" {
		return false
	}
	var mem, t uint32
	var p uint8
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &mem, &t, &p); err != nil || mem != 64*1024 || t != 3 || p != 4 {
		return false
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil || len(salt) != 16 {
		return false
	}
	expected, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil || len(expected) != 32 {
		return false
	}
	computed := argon2.IDKey([]byte(password), salt, t, mem, p, uint32(len(expected)))
	return subtle.ConstantTimeCompare(computed, expected) == 1
}

func HashToken(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}
