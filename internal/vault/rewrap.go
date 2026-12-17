package vault

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// A separate Vault instance may already have rotated the key in this DB.
// Check inside the transaction so a stale instance can never commit old DEKs.
func checkEnvelopeKey(ctx context.Context, tx *sql.Tx, key []byte, ver int) error {
	var keyID string
	var active int
	if err := tx.QueryRowContext(ctx, `SELECT key_id, active_key_version FROM vault_meta WHERE id=1`).Scan(&keyID, &active); err != nil {
		return err
	}
	if active != ver || keyID != keyFingerprint(key) {
		return ErrInvalidMasterKey
	}
	return nil
}

func blobDEKAAD(tag string, keyVer int) []byte {
	return []byte(fmt.Sprintf("duobei:blob-dek:%s:%d", tag, keyVer))
}

func HookTag(id string, rev int) string { return fmt.Sprintf("%s:v%d", id, rev) }
func SigningTag(id string) string       { return "signing:" + id }

// rewrapAll runs before vault_meta changes, under the rotation write lock.
// Only DEKs are opened; the payloads and their original AAD remain untouched.
func rewrapAll(ctx context.Context, tx *sql.Tx, oldKey, newKey []byte, newVer int) error {
	if err := checkEnvelopeKey(ctx, tx, oldKey, newVer-1); err != nil {
		return err
	}
	for _, table := range []struct {
		name, query, update string
		aad                 func(string, int, int) []byte
	}{
		{"credentials", `SELECT id, version, key_version, wrapped_key FROM credentials`,
			`UPDATE credentials SET key_version=?, wrapped_key=? WHERE id=? AND version=?`, dekAAD},
		{"credential_versions", `SELECT credential_id, version, key_version, wrapped_key FROM credential_versions`,
			`UPDATE credential_versions SET key_version=?, wrapped_key=? WHERE credential_id=? AND version=?`, dekAAD},
		{"hook_versions", `SELECT hook_id, rev, key_version, wrapped_key FROM hook_versions`,
			`UPDATE hook_versions SET key_version=?, wrapped_key=? WHERE hook_id=? AND rev=?`,
			func(id string, rev, ver int) []byte { return blobDEKAAD(HookTag(id, rev), ver) }},
		{"signing_keys", `SELECT id, key_version, key_version, wrapped_key FROM signing_keys`,
			`UPDATE signing_keys SET key_version=?, wrapped_key=? WHERE id=? AND key_version=?`,
			func(id string, _, ver int) []byte { return blobDEKAAD(SigningTag(id), ver) }},
	} {
		rows, err := tx.QueryContext(ctx, table.query)
		if err != nil {
			return err
		}
		// Never update a table while iterating an open SQLite cursor on it.
		type envelope struct {
			id       string
			rev, ver int
			wrapped  []byte
		}
		var records []envelope
		for rows.Next() {
			var e envelope
			if err := rows.Scan(&e.id, &e.rev, &e.ver, &e.wrapped); err != nil {
				rows.Close()
				return err
			}
			records = append(records, e)
		}
		if err := errors.Join(rows.Close(), rows.Err()); err != nil {
			return err
		}
		for _, e := range records {
			if e.ver != newVer-1 {
				return fmt.Errorf("%s %s: unexpected key version %d", table.name, e.id, e.ver)
			}
			dek, err := openWithAAD(oldKey, e.wrapped, table.aad(e.id, e.rev, e.ver))
			if err != nil {
				return fmt.Errorf("unwrap DEK for %s %s: %w", table.name, e.id, err)
			}
			wrapped, err := sealWithAAD(newKey, dek, table.aad(e.id, e.rev, newVer))
			clear(dek)
			if err != nil {
				return err
			}
			result, err := tx.ExecContext(ctx, table.update, newVer, wrapped, e.id, e.rev)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil || n != 1 {
				return fmt.Errorf("failed to rewrap %s %s", table.name, e.id)
			}
		}
	}
	return nil
}
