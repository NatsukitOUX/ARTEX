package db

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

const ChatGPTPlanOAuthCredentialType = "chatgpt_plan_oauth"

// ChatGPTPlanModelProfile stores only an account reference and catalog model.
// The OAuth token remains in the separately encrypted credential record.
type ChatGPTPlanModelProfile struct {
	ID             int64     `json:"id"`
	Name           string    `json:"name"`
	CredentialType string    `json:"credential_type"`
	AccountID      int64     `json:"account_id"`
	Model          string    `json:"model"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

const planProfileCols = "id,name,credential_type,account_id,model,created_at,updated_at"

func scanPlanProfile(row interface{ Scan(...any) error }) (*ChatGPTPlanModelProfile, error) {
	var p ChatGPTPlanModelProfile
	err := row.Scan(&p.ID, &p.Name, &p.CredentialType, &p.AccountID, &p.Model, &p.CreatedAt, &p.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func (d *DB) ListChatGPTPlanModelProfiles(ctx context.Context) ([]ChatGPTPlanModelProfile, error) {
	rows, err := d.QueryContext(ctx, "SELECT "+planProfileCols+" FROM chatgpt_plan_model_profiles ORDER BY id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatGPTPlanModelProfile{}
	for rows.Next() {
		p, err := scanPlanProfile(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *p)
	}
	return out, rows.Err()
}

func (d *DB) ChatGPTPlanModelProfile(ctx context.Context, id int64) (*ChatGPTPlanModelProfile, error) {
	p, err := scanPlanProfile(d.QueryRowContext(ctx, "SELECT "+planProfileCols+" FROM chatgpt_plan_model_profiles WHERE id=$1", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return p, err
}

func (d *DB) SaveChatGPTPlanModelProfile(ctx context.Context, p *ChatGPTPlanModelProfile) error {
	if p.CredentialType != ChatGPTPlanOAuthCredentialType || p.AccountID <= 0 || p.Name == "" || len(p.Name) > 120 || p.Model == "" || len(p.Model) > 128 {
		return errors.New("invalid ChatGPT plan model profile")
	}
	if p.ID == 0 {
		return d.QueryRowContext(ctx, `INSERT INTO chatgpt_plan_model_profiles(name,credential_type,account_id,model)
   VALUES($1,$2,$3,$4) RETURNING id,created_at,updated_at`, p.Name, p.CredentialType, p.AccountID, p.Model).Scan(&p.ID, &p.CreatedAt, &p.UpdatedAt)
	}
	return d.QueryRowContext(ctx, `UPDATE chatgpt_plan_model_profiles SET name=$1,account_id=$2,model=$3,updated_at=now()
  WHERE id=$4 RETURNING created_at,updated_at`, p.Name, p.AccountID, p.Model, p.ID).Scan(&p.CreatedAt, &p.UpdatedAt)
}

func (d *DB) DeleteChatGPTPlanModelProfile(ctx context.Context, id int64) (bool, error) {
	result, err := d.ExecContext(ctx, "DELETE FROM chatgpt_plan_model_profiles WHERE id=$1", id)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}
