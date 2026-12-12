package db

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"time"
)

// ChatGPTPlanPilotTask is the durable record of a live pilot task: the one
// target its owner approved, and the single GET claim.
type ChatGPTPlanPilotTask struct {
	TaskID     int64
	TargetURL  string
	TargetIP   netip.Addr
	PreparedBy string
	PreparedAt time.Time
	// The claim; Claimed is false until a dispatch takes it.
	Claimed       bool
	ClaimedAt     time.Time
	IntentID      int64
	ToolUseID     string
	RequestDigest string
}

// ErrChatGPTPlanPilotGETUsed means the pilot task's single GET was already
// claimed. Nothing was reserved or started for the refused dispatch.
var ErrChatGPTPlanPilotGETUsed = errors.New("the pilot task has already used its single HTTP GET")

// CreateChatGPTPlanPilotTask marks a task as a live pilot with its approved
// target. A task is marked once.
func (d *DB) CreateChatGPTPlanPilotTask(ctx context.Context, taskID int64, targetURL string, targetIP netip.Addr, preparedBy string) error {
	if taskID <= 0 || !targetIP.IsValid() || preparedBy == "" {
		return errors.New("invalid pilot task record")
	}
	_, err := d.ExecContext(ctx, `INSERT INTO chatgpt_plan_pilot_tasks(task_id,target_url,target_ip,prepared_by) VALUES($1,$2,$3::inet,$4)`,
		taskID, targetURL, targetIP.Unmap().String(), preparedBy)
	return err
}

// ChatGPTPlanPilotTaskOf returns the pilot record of a task, or nil when the
// task is not a pilot.
func (d *DB) ChatGPTPlanPilotTaskOf(ctx context.Context, taskID int64) (*ChatGPTPlanPilotTask, error) {
	var p ChatGPTPlanPilotTask
	var ip string
	var claimedAt sql.NullTime
	var intent sql.NullInt64
	var toolUse, digest sql.NullString
	err := d.QueryRowContext(ctx, `SELECT task_id,target_url,host(target_ip),prepared_by,prepared_at,get_claimed_at,get_intent_id,get_tool_use_id,get_request_digest
 FROM chatgpt_plan_pilot_tasks WHERE task_id=$1`, taskID).Scan(&p.TaskID, &p.TargetURL, &ip, &p.PreparedBy, &p.PreparedAt, &claimedAt, &intent, &toolUse, &digest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if p.TargetIP, err = netip.ParseAddr(ip); err != nil {
		return nil, err
	}
	p.Claimed, p.ClaimedAt, p.IntentID, p.ToolUseID, p.RequestDigest = claimedAt.Valid, claimedAt.Time, intent.Int64, toolUse.String, digest.String
	return &p, nil
}

// ClaimChatGPTPlanPilotGET takes the pilot task's single GET for one tool call
// of one intent and one exact sandbox request. It succeeds for exactly one
// caller, however many ask and from however many processes; every other
// caller gets ErrChatGPTPlanPilotGETUsed. The claim is never released.
func (d *DB) ClaimChatGPTPlanPilotGET(ctx context.Context, taskID, intentID int64, toolUseID, requestDigest string) error {
	if intentID <= 0 || toolUseID == "" || len(requestDigest) != 64 {
		return errors.New("invalid pilot GET claim")
	}
	res, err := d.ExecContext(ctx, `UPDATE chatgpt_plan_pilot_tasks SET get_claimed_at=now(), get_intent_id=$2, get_tool_use_id=$3, get_request_digest=$4
 WHERE task_id=$1 AND get_claimed_at IS NULL`, taskID, intentID, toolUseID, requestDigest)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return ErrChatGPTPlanPilotGETUsed
	}
	return nil
}

// ChatGPTPlanPilotGETDelivered reports whether the pilot task's single GET
// was claimed, dispatched and completed without error, and the intent that
// made it has finished. It reads host records only, never model text.
func (d *DB) ChatGPTPlanPilotGETDelivered(ctx context.Context, taskID int64) (bool, error) {
	var ok bool
	err := d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM chatgpt_plan_pilot_tasks p
 JOIN chatgpt_plan_tool_calls c ON c.task_id=p.task_id AND c.tool_use_id=p.get_tool_use_id AND c.intent_id=p.get_intent_id
 JOIN exploration_nodes n ON n.id=p.get_intent_id AND n.kind='intent'
 WHERE p.task_id=$1 AND p.get_claimed_at IS NOT NULL AND c.state='completed' AND c.dispatched
   AND c.result_is_error IS NOT TRUE AND n.state='done')`, taskID).Scan(&ok)
	return ok, err
}
