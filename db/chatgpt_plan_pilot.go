package db

import (
	"context"
	"database/sql"
	"errors"
	"net/netip"
	"sync"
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
	// ToolTier is the tool tier the task was prepared with; it never changes.
	ToolTier int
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
	return d.CreateChatGPTPlanPilotTaskTier(ctx, taskID, targetURL, targetIP, preparedBy, 0)
}

// CreateChatGPTPlanPilotTaskTier is CreateChatGPTPlanPilotTask with the
// task's tool tier. The database refuses a tier it does not know, a later
// change of the tier, and a task that has source tasks.
func (d *DB) CreateChatGPTPlanPilotTaskTier(ctx context.Context, taskID int64, targetURL string, targetIP netip.Addr, preparedBy string, toolTier int) error {
	if taskID <= 0 || !targetIP.IsValid() || preparedBy == "" || toolTier < 0 {
		return errors.New("invalid pilot task record")
	}
	_, err := d.ExecContext(ctx, `INSERT INTO chatgpt_plan_pilot_tasks(task_id,target_url,target_ip,prepared_by,tool_tier) VALUES($1,$2,$3::inet,$4,$5)`,
		taskID, targetURL, targetIP.Unmap().String(), preparedBy, toolTier)
	return err
}

// ChatGPTPlanTaskCapturedExchanges returns the ids of the traffic exchanges
// the runner bound to executions of this task. Nothing a proxy delivered or a
// worker sent contributes to that binding.
func (d *DB) ChatGPTPlanTaskCapturedExchanges(ctx context.Context, taskID int64) (map[string]bool, error) {
	rows, err := d.QueryContext(ctx, `SELECT exchange_id FROM chatgpt_plan_execution_captures WHERE task_id=$1`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// ChatGPTPlanPilotTaskOf returns the pilot record of a task, or nil when the
// task is not a pilot.
func (d *DB) ChatGPTPlanPilotTaskOf(ctx context.Context, taskID int64) (*ChatGPTPlanPilotTask, error) {
	var p ChatGPTPlanPilotTask
	var ip string
	var claimedAt sql.NullTime
	var intent sql.NullInt64
	var toolUse, digest sql.NullString
	err := d.QueryRowContext(ctx, `SELECT task_id,target_url,host(target_ip),prepared_by,prepared_at,tool_tier,get_claimed_at,get_intent_id,get_tool_use_id,get_request_digest
 FROM chatgpt_plan_pilot_tasks WHERE task_id=$1`, taskID).Scan(&p.TaskID, &p.TargetURL, &ip, &p.PreparedBy, &p.PreparedAt, &p.ToolTier, &claimedAt, &intent, &toolUse, &digest)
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

// ChatGPTPlanPilotAccount returns the account a pilot task is bound to (its
// immutable task identity), or 0 when the task is not a pilot.
func (d *DB) ChatGPTPlanPilotAccount(ctx context.Context, taskID int64) (int64, error) {
	var account int64
	err := d.QueryRowContext(ctx, `SELECT i.account_id FROM chatgpt_plan_pilot_tasks p
 JOIN chatgpt_plan_task_identity i ON i.task_id=p.task_id WHERE p.task_id=$1`, taskID).Scan(&account)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return account, err
}

// ChatGPTPlanPilotTasksInFlight returns the other pilot tasks of an account
// that can still send model requests by themselves: started (a process has
// claimed them), not finished and not held. A held task sends nothing until
// an operator resumes it, so it does not count.
func (d *DB) ChatGPTPlanPilotTasksInFlight(ctx context.Context, accountID, except int64) ([]int64, error) {
	return d.pilotTaskIDs(ctx, `SELECT p.task_id FROM chatgpt_plan_pilot_tasks p
 JOIN chatgpt_plan_task_identity i ON i.task_id=p.task_id
 JOIN tasks t ON t.id=p.task_id
 WHERE i.account_id=$1 AND p.task_id<>$2 AND t.deleted_at IS NULL AND t.status NOT IN ('done','failed','timeout')
   AND EXISTS(SELECT 1 FROM chatgpt_plan_resume_claims c WHERE c.task_id=p.task_id)
   AND NOT EXISTS(SELECT 1 FROM chatgpt_plan_recovery_holds h WHERE h.task_id=p.task_id)
 ORDER BY p.task_id`, accountID, except)
}

// ChatGPTPlanPilotTasksPrepared returns the other pilot tasks of an account
// that are prepared and could still be started: never claimed, not held, not
// finished, with a consent that is neither revoked nor expired.
func (d *DB) ChatGPTPlanPilotTasksPrepared(ctx context.Context, accountID, except int64) ([]int64, error) {
	return d.pilotTaskIDs(ctx, `SELECT p.task_id FROM chatgpt_plan_pilot_tasks p
 JOIN chatgpt_plan_task_identity i ON i.task_id=p.task_id
 JOIN tasks t ON t.id=p.task_id
 WHERE i.account_id=$1 AND p.task_id<>$2 AND t.deleted_at IS NULL AND t.status NOT IN ('done','failed','timeout')
   AND NOT EXISTS(SELECT 1 FROM chatgpt_plan_resume_claims c WHERE c.task_id=p.task_id)
   AND NOT EXISTS(SELECT 1 FROM chatgpt_plan_recovery_holds h WHERE h.task_id=p.task_id)
   AND EXISTS(SELECT 1 FROM chatgpt_plan_run_authorizations a WHERE a.task_id=p.task_id AND a.revoked_at IS NULL AND a.expires_at>now())
 ORDER BY p.task_id`, accountID, except)
}

func (d *DB) pilotTaskIDs(ctx context.Context, query string, args ...any) ([]int64, error) {
	rows, err := d.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ChatGPTPlanPilotPreparation marks, for as long as this process lives and
// until the task is started, that this process prepared a pilot task. It is
// a session advisory lock on its own connection, so it ends with the process
// and needs no cleanup after a crash.
type ChatGPTPlanPilotPreparation struct {
	key  int64
	mu   sync.Mutex
	conn *sql.Conn
}

func planPilotPreparationKey(taskID int64) (int64, bool) {
	if taskID <= 0 || taskID > 0xffffffff {
		return 0, false
	}
	return int64(0x50323042)<<32 | taskID, true
}

// HoldChatGPTPlanPilotPreparation takes the preparation mark of a task. It
// fails when another live session holds it.
func (d *DB) HoldChatGPTPlanPilotPreparation(ctx context.Context, taskID int64) (*ChatGPTPlanPilotPreparation, error) {
	key, ok := planPilotPreparationKey(taskID)
	if !ok {
		return nil, ErrChatGPTPlanRunUnauthorized
	}
	conn, err := d.Conn(ctx)
	if err != nil {
		return nil, err
	}
	var locked bool
	if err := conn.QueryRowContext(ctx, `SELECT pg_try_advisory_lock($1)`, key).Scan(&locked); err != nil || !locked {
		conn.Close()
		if err == nil {
			err = ErrChatGPTPlanTaskClaimed
		}
		return nil, err
	}
	return &ChatGPTPlanPilotPreparation{key: key, conn: conn}, nil
}

// Release gives the mark up. It is safe to call more than once.
func (p *ChatGPTPlanPilotPreparation) Release() {
	if p == nil {
		return
	}
	p.mu.Lock()
	conn := p.conn
	p.conn = nil
	p.mu.Unlock()
	if conn == nil {
		return
	}
	_, _ = conn.ExecContext(context.Background(), `SELECT pg_advisory_unlock($1)`, p.key)
	_ = conn.Close()
}

// ChatGPTPlanPilotPreparationHeld reports whether some live database session
// holds the preparation mark of a task: the panel process that prepared it is
// still running and has not started it.
func (d *DB) ChatGPTPlanPilotPreparationHeld(ctx context.Context, taskID int64) (bool, error) {
	key, ok := planPilotPreparationKey(taskID)
	if !ok {
		return false, nil
	}
	var held bool
	err := d.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND granted
 AND database=(SELECT oid FROM pg_database WHERE datname=current_database())
 AND ((classid::bigint<<32) | objid::bigint)=$1)`, key).Scan(&held)
	return held, err
}

// ChatGPTPlanPilotCaptureState is what the host's records say about the
// evidence of a pilot task's single request.
type ChatGPTPlanPilotCaptureState struct {
	// Claimed: a dispatch took the task's single GET.
	Claimed bool `json:"claimed"`
	// Executed: the claimed call was dispatched and its result is stored.
	Executed bool `json:"executed"`
	// Exchanges and Complete count the exchanges the runner bound to the
	// task's executions, and those of them stored completely.
	Exchanges int `json:"exchanges"`
	Complete  int `json:"complete"`
	// Missing: the request ran and nothing was captured for it.
	Missing bool `json:"missing"`
}

// ChatGPTPlanPilotCapture reads the capture state of a pilot task. For a task
// that is not a pilot everything is zero.
func (d *DB) ChatGPTPlanPilotCapture(ctx context.Context, taskID int64) (ChatGPTPlanPilotCaptureState, error) {
	var st ChatGPTPlanPilotCaptureState
	err := d.QueryRowContext(ctx, `SELECT
 COALESCE((SELECT get_claimed_at IS NOT NULL FROM chatgpt_plan_pilot_tasks WHERE task_id=$1), false),
 EXISTS(SELECT 1 FROM chatgpt_plan_pilot_tasks p
   JOIN chatgpt_plan_tool_calls c ON c.task_id=p.task_id AND c.tool_use_id=p.get_tool_use_id AND c.intent_id=p.get_intent_id
   WHERE p.task_id=$1 AND p.get_claimed_at IS NOT NULL AND c.dispatched AND c.state='completed'),
 (SELECT count(*) FROM chatgpt_plan_execution_captures WHERE task_id=$1),
 (SELECT count(*) FROM chatgpt_plan_execution_captures WHERE task_id=$1 AND complete)`, taskID).
		Scan(&st.Claimed, &st.Executed, &st.Exchanges, &st.Complete)
	st.Missing = st.Executed && st.Exchanges == 0
	return st, err
}
