package db

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/google/uuid"
)

// ChatGPTPlanCredential is deliberately separate from LLMProfile. Tokens are
// never serialized to an API response, added to a provider pool, or archived.
type ChatGPTPlanCredential struct {
	ID           int64     `json:"id"`
	OwnerSubject string    `json:"-"`
	ClientID     string    `json:"client_id"`
	Issuer       string    `json:"-"`
	Subject      string    `json:"-"`
	Email        string    `json:"email"`
	Scopes       string    `json:"scopes"`
	AccessToken  string    `json:"-"`
	RefreshToken string    `json:"-"`
	IDToken      string    `json:"-"`
	TokenType    string    `json:"-"`
	ExpiresAt    time.Time `json:"expires_at"`
	Revision     int64     `json:"-"`
}

// ChatGPTPlanHostID persists once for this installation, including after sign-out.
func (d *DB) ChatGPTPlanHostID(ctx context.Context) (string, error) {
	var id string
	err := d.QueryRowContext(ctx, `SELECT host_id FROM chatgpt_plan_host WHERE id=1`).Scan(&id)
	if err == nil {
		return id, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	newID, err := uuid.NewRandom()
	if err != nil {
		return "", err
	}
	id = "urn:uuid:" + newID.String()
	err = d.QueryRowContext(ctx, `INSERT INTO chatgpt_plan_host(id,host_id) VALUES(1,$1)
        ON CONFLICT(id) DO UPDATE SET host_id=chatgpt_plan_host.host_id RETURNING host_id`, id).Scan(&id)
	return id, err
}

func (d *DB) ListChatGPTPlanCredentials(ctx context.Context) ([]ChatGPTPlanCredential, error) {
	proxyPoolKeyMu.RLock()
	defer proxyPoolKeyMu.RUnlock()
	rows, err := d.QueryContext(ctx, `SELECT id,COALESCE(owner_subject,''),client_id,issuer,subject,email,scopes,access_token,refresh_token,id_token,token_type,expires_at,revision FROM chatgpt_plan_credentials ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatGPTPlanCredential{}
	for rows.Next() {
		var c ChatGPTPlanCredential
		if err := rows.Scan(&c.ID, &c.OwnerSubject, &c.ClientID, &c.Issuer, &c.Subject, &c.Email, &c.Scopes, &c.AccessToken, &c.RefreshToken, &c.IDToken, &c.TokenType, &c.ExpiresAt, &c.Revision); err != nil {
			return nil, err
		}
		if err := openPlanTokens(&c); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (d *DB) ChatGPTPlanCredential(ctx context.Context, id int64) (*ChatGPTPlanCredential, error) {
	proxyPoolKeyMu.RLock()
	defer proxyPoolKeyMu.RUnlock()
	var c ChatGPTPlanCredential
	err := d.QueryRowContext(ctx, `SELECT id,COALESCE(owner_subject,''),client_id,issuer,subject,email,scopes,access_token,refresh_token,id_token,token_type,expires_at,revision FROM chatgpt_plan_credentials WHERE id=$1`, id).Scan(&c.ID, &c.OwnerSubject, &c.ClientID, &c.Issuer, &c.Subject, &c.Email, &c.Scopes, &c.AccessToken, &c.RefreshToken, &c.IDToken, &c.TokenType, &c.ExpiresAt, &c.Revision)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, openPlanTokens(&c)
}

func openPlanTokens(c *ChatGPTPlanCredential) (err error) {
	if c.AccessToken, err = openSecret(colPlanAccess, c.AccessToken); err != nil {
		return err
	}
	if c.RefreshToken, err = openSecret(colPlanRefresh, c.RefreshToken); err != nil {
		return err
	}
	c.IDToken, err = openSecret(colPlanID, c.IDToken)
	return err
}

func sealPlanTokens(c *ChatGPTPlanCredential) (access, refresh, id string, err error) {
	if access, err = sealSecret(colPlanAccess, c.AccessToken); err != nil {
		return
	}
	if refresh, err = sealSecret(colPlanRefresh, c.RefreshToken); err != nil {
		return
	}
	id, err = sealSecret(colPlanID, c.IDToken)
	return
}

func (d *DB) SaveChatGPTPlanCredential(ctx context.Context, c *ChatGPTPlanCredential) error {
	proxyPoolKeyMu.RLock()
	defer proxyPoolKeyMu.RUnlock()
	if c.ClientID == "" || c.ClientID == "dynamic_agent_client" || c.Subject == "" || c.TokenType != "Bearer" || c.AccessToken == "" || c.RefreshToken == "" || c.IDToken == "" {
		return errors.New("incomplete ChatGPT plan credential")
	}
	access, refresh, id, err := sealPlanTokens(c)
	if err != nil {
		return err
	}
	// Existing registration identity must never be replaced by an email match
	// or a new ID token for a different subject.
	return d.QueryRowContext(ctx, `INSERT INTO chatgpt_plan_credentials(client_id,issuer,subject,email,scopes,access_token,refresh_token,id_token,token_type,expires_at,owner_subject)
        VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,NULLIF($11,''))
        ON CONFLICT(client_id) DO UPDATE SET email=EXCLUDED.email,scopes=EXCLUDED.scopes,access_token=EXCLUDED.access_token,refresh_token=EXCLUDED.refresh_token,id_token=EXCLUDED.id_token,expires_at=EXCLUDED.expires_at,owner_subject=COALESCE(chatgpt_plan_credentials.owner_subject,EXCLUDED.owner_subject),revision=chatgpt_plan_credentials.revision+1,updated_at=now()
        WHERE chatgpt_plan_credentials.issuer=EXCLUDED.issuer AND chatgpt_plan_credentials.subject=EXCLUDED.subject
          AND (chatgpt_plan_credentials.owner_subject IS NULL OR chatgpt_plan_credentials.owner_subject=EXCLUDED.owner_subject)
        RETURNING id,revision`, c.ClientID, c.Issuer, c.Subject, c.Email, c.Scopes, access, refresh, id, c.TokenType, c.ExpiresAt, c.OwnerSubject).Scan(&c.ID, &c.Revision)
}

// ReplaceChatGPTPlanTokens is a compare-and-swap for refresh rotation. A stale
// process cannot overwrite a newer refresh token.
func (d *DB) ReplaceChatGPTPlanTokens(ctx context.Context, c *ChatGPTPlanCredential) (bool, error) {
	proxyPoolKeyMu.RLock()
	defer proxyPoolKeyMu.RUnlock()
	access, refresh, id, err := sealPlanTokens(c)
	if err != nil {
		return false, err
	}
	res, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_credentials SET access_token=$1,refresh_token=$2,id_token=$3,scopes=$4,expires_at=$5,revision=revision+1,updated_at=now() WHERE id=$6 AND revision=$7 AND client_id=$8 AND subject=$9`, access, refresh, id, c.Scopes, c.ExpiresAt, c.ID, c.Revision, c.ClientID, c.Subject)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if n == 1 {
		c.Revision++
	}
	return n == 1, err
}

func (d *DB) DeleteChatGPTPlanCredential(ctx context.Context, id int64, revision int64) (bool, error) {
	res, err := d.ExecContext(ctx, `DELETE FROM chatgpt_plan_credentials WHERE id=$1 AND revision=$2`, id, revision)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// WithChatGPTPlanCredentialLock serializes refresh and revocation across ARTEX
// processes sharing PostgreSQL. The transaction holds a transaction-scoped advisory
// lock only for the callback; rollback releases it even on an error.
func (d *DB) WithChatGPTPlanCredentialLock(ctx context.Context, id int64, fn func() error) error {
	if id <= 0 {
		return errors.New("invalid ChatGPT plan credential ID")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback() //nolint:errcheck
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(7337742000)+id); err != nil {
		return err
	}
	return fn()
}

// ChatGPTPlanAccount contains only display metadata. No token column is
// selected by ListChatGPTPlanAccounts.
type ChatGPTPlanAccount struct {
	ID        int64     `json:"id"`
	ClientID  string    `json:"client_id"`
	Issuer    string    `json:"-"`
	Subject   string    `json:"-"`
	Email     string    `json:"email"`
	Scopes    string    `json:"-"`
	TokenType string    `json:"-"`
	Connected bool      `json:"connected"`
	ExpiresAt time.Time `json:"expires_at"`
}

func (d *DB) ListChatGPTPlanAccounts(ctx context.Context) ([]ChatGPTPlanAccount, error) {
	rows, err := d.QueryContext(ctx, `SELECT id,client_id,issuer,subject,email,scopes,token_type,access_token<>'' AND refresh_token<>'',expires_at FROM chatgpt_plan_credentials ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatGPTPlanAccount{}
	for rows.Next() {
		var c ChatGPTPlanAccount
		if err := rows.Scan(&c.ID, &c.ClientID, &c.Issuer, &c.Subject, &c.Email, &c.Scopes, &c.TokenType, &c.Connected, &c.ExpiresAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ClearChatGPTPlanTokens retains the issued registration and verified identity
// after a terminal refresh error so reauthorization can reuse its client ID.
func (d *DB) ClearChatGPTPlanTokens(ctx context.Context, id, revision int64) (bool, error) {
	proxyPoolKeyMu.RLock()
	defer proxyPoolKeyMu.RUnlock()
	res, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_credentials SET access_token='',refresh_token='',id_token='',scopes='',expires_at=now(),revision=revision+1,updated_at=now() WHERE id=$1 AND revision=$2`, id, revision)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
