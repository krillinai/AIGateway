// Package dshauth persists short-lived browser grants and DSH-only model credentials.
package dshauth

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

var ErrNotFound = errors.New("DSH authorization or credential not found")

type Grant struct {
	CodeHash, UserID, RedirectURI, Challenge string
	ExpiresAt                                time.Time
}

type Credential struct {
	ID, Hash, UserID string
	ExpiresAt        time.Time
	Revoked          bool
}

type Account struct {
	UserID string `json:"user_id"`
	Name   string `json:"name"`
}

type Store interface {
	StartBrowserFlow(ctx context.Context, hash, query string, now, expires time.Time) error
	BrowserFlow(ctx context.Context, hash string, now time.Time) (string, error)
	FinishBrowserFlow(ctx context.Context, hash string, grant *Grant, now time.Time) error
	Exchange(ctx context.Context, codeHash, redirect, challenge string, legacyCredential *Credential, now time.Time) (Account, error)
	Credential(ctx context.Context, hash string) (Credential, error)
	UseCredential(ctx context.Context, id string, now time.Time) error
	Revoke(ctx context.Context, hash string, now time.Time) error
}

type PostgresStore struct{ db *pgxpool.Pool }

func NewPostgresStore(db *pgxpool.Pool) *PostgresStore { return &PostgresStore{db: db} }

func (s *PostgresStore) StartBrowserFlow(ctx context.Context, hash, query string, now, expires time.Time) error {
	if _, err := s.db.Exec(ctx, `DELETE FROM dsh_browser_authorizations WHERE expires_at <= $1`, now); err != nil {
		return err
	}
	_, err := s.db.Exec(ctx, `INSERT INTO dsh_browser_authorizations (flow_hash, authorize_query, expires_at)
		VALUES ($1, $2, $3)`, hash, query, expires)
	return err
}

func (s *PostgresStore) BrowserFlow(ctx context.Context, hash string, now time.Time) (string, error) {
	var query string
	err := s.db.QueryRow(ctx, `SELECT authorize_query FROM dsh_browser_authorizations
		WHERE flow_hash = $1 AND expires_at > $2`, hash, now).Scan(&query)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return query, err
}

func (s *PostgresStore) FinishBrowserFlow(ctx context.Context, hash string, grant *Grant, now time.Time) error {
	if grant != nil {
		if _, err := s.db.Exec(ctx, `DELETE FROM dsh_authorization_codes WHERE expires_at <= $1`, now); err != nil {
			return err
		}
	}
	return pgx.BeginFunc(ctx, s.db, func(tx pgx.Tx) error {
		result, err := tx.Exec(ctx, `DELETE FROM dsh_browser_authorizations WHERE flow_hash = $1 AND expires_at > $2`, hash, now)
		if err != nil {
			return err
		}
		if result.RowsAffected() != 1 {
			return ErrNotFound
		}
		if grant == nil {
			return nil
		}
		// Lock the account before inserting a code so that disabling it can
		// invalidate every grant even when approval happens concurrently.
		result, err = tx.Exec(ctx, `INSERT INTO dsh_authorization_codes (code_hash, user_id, redirect_uri, pkce_challenge, expires_at)
			SELECT $1, user_id, $3, $4, $5 FROM accounts WHERE user_id = $2 AND status = 'active' FOR SHARE`,
			grant.CodeHash, grant.UserID, grant.RedirectURI, grant.Challenge, grant.ExpiresAt)
		if err == nil && result.RowsAffected() != 1 {
			return ErrNotFound
		}
		return err
	})
}

func (s *PostgresStore) Exchange(ctx context.Context, codeHash, redirect, challenge string, legacyCredential *Credential, now time.Time) (Account, error) {
	var account Account
	var credentialID, credentialHash, expiresAt any
	if legacyCredential != nil {
		credentialID, credentialHash, expiresAt = legacyCredential.ID, legacyCredential.Hash, legacyCredential.ExpiresAt
	}
	// Consume the code once. Legacy exchanges also create their credential atomically.
	err := s.db.QueryRow(ctx, `WITH active_account AS MATERIALIZED (
		SELECT a.user_id, a.name FROM accounts AS a JOIN dsh_authorization_codes AS codes USING (user_id)
		WHERE codes.code_hash = $1 AND codes.redirect_uri = $2 AND codes.pkce_challenge = $3
		  AND codes.expires_at > $4 AND a.status = 'active'
		FOR SHARE OF a
	), consumed AS (
		DELETE FROM dsh_authorization_codes AS codes USING active_account AS a
		WHERE codes.code_hash = $1 AND a.user_id = codes.user_id
		RETURNING codes.user_id, a.name
	), issued AS (
		INSERT INTO dsh_model_credentials (credential_id, token_hash, user_id, created_at, expires_at)
		SELECT $5, $6, user_id, $4, $7 FROM consumed WHERE $5::text IS NOT NULL
	)
	SELECT user_id, name FROM consumed`,
		codeHash, redirect, challenge, now, credentialID, credentialHash, expiresAt).Scan(&account.UserID, &account.Name)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return account, err
}

func (s *PostgresStore) Credential(ctx context.Context, hash string) (Credential, error) {
	credential := Credential{Hash: hash}
	err := s.db.QueryRow(ctx, `SELECT credential_id, user_id, expires_at, revoked_at IS NOT NULL
		FROM dsh_model_credentials WHERE token_hash = $1`, hash).
		Scan(&credential.ID, &credential.UserID, &credential.ExpiresAt, &credential.Revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		err = ErrNotFound
	}
	return credential, err
}

func (s *PostgresStore) UseCredential(ctx context.Context, id string, now time.Time) error {
	result, err := s.db.Exec(ctx, `UPDATE dsh_model_credentials SET last_used_at = GREATEST(last_used_at, $2)
		WHERE credential_id = $1 AND revoked_at IS NULL AND expires_at > $2`, id, now)
	if err == nil && result.RowsAffected() != 1 {
		return ErrNotFound
	}
	return err
}

func (s *PostgresStore) Revoke(ctx context.Context, hash string, now time.Time) error {
	_, err := s.db.Exec(ctx, `UPDATE dsh_model_credentials SET revoked_at = $2
		WHERE token_hash = $1 AND revoked_at IS NULL`, hash, now)
	return err
}
