package db

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"time"
)

// ChatGPTPlanUsageDay is one UTC day of one account's guarded model requests
// on one route.
type ChatGPTPlanUsageDay struct {
	Day          string `json:"day"`
	AccountID    int64  `json:"account_id"`
	Route        string `json:"route"`
	Requests     int    `json:"requests"`
	Completed    int    `json:"completed"`
	Failed       int    `json:"failed"`
	Unfinished   int    `json:"unfinished"`
	Retries      int    `json:"retries"`
	Tasks        int    `json:"tasks"`
	InputTokens  int64  `json:"input_tokens"`
	OutputTokens int64  `json:"output_tokens"`
}

// ChatGPTPlanUsageTask is one task's share of the ledger.
type ChatGPTPlanUsageTask struct {
	TaskID       int64     `json:"task_id"`
	AccountID    int64     `json:"account_id"`
	Model        string    `json:"model"`
	Route        string    `json:"route"`
	Requests     int       `json:"requests"`
	Failed       int       `json:"failed"`
	InputTokens  int64     `json:"input_tokens"`
	OutputTokens int64     `json:"output_tokens"`
	First        time.Time `json:"first_request_at"`
	Last         time.Time `json:"last_request_at"`
	// FailureKinds are the fixed failure labels recorded for the task.
	FailureKinds []string `json:"failure_kinds"`
}

// ChatGPTPlanUsageToday is what counts against the daily limits right now.
type ChatGPTPlanUsageToday struct {
	Day string `json:"day"`
	// Accounts is today's live request count of each of the actor's accounts.
	Accounts map[int64]int `json:"accounts"`
	// System is today's live request count of the whole database, all owners.
	System int `json:"system"`
}

// ChatGPTPlanUsageLedger is the owner's view of the usage ledger: the days
// and tasks of their own requests, and today's counts. Only counts and fixed
// labels are stored in the ledger; nothing of a request or a response.
type ChatGPTPlanUsageLedger struct {
	Days  []ChatGPTPlanUsageDay  `json:"days"`
	Tasks []ChatGPTPlanUsageTask `json:"tasks"`
	Today ChatGPTPlanUsageToday  `json:"today"`
}

// ChatGPTPlanUsage reads the ledger for one owner over the last days UTC days
// (1 to 366), today included.
func (d *DB) ChatGPTPlanUsage(ctx context.Context, actor string, days int) (*ChatGPTPlanUsageLedger, error) {
	if actor == "" || days < 1 || days > 366 {
		return nil, errors.New("an owner and 1 to 366 days are required")
	}
	out := &ChatGPTPlanUsageLedger{Days: []ChatGPTPlanUsageDay{}, Tasks: []ChatGPTPlanUsageTask{}, Today: ChatGPTPlanUsageToday{Accounts: map[int64]int{}}}
	const window = `usage_day > (now() AT TIME ZONE 'UTC')::date - $2::int`
	rows, err := d.QueryContext(ctx, `SELECT usage_day::text, account_id, route, count(*),
 count(*) FILTER (WHERE state='completed'), count(*) FILTER (WHERE state='failed'), count(*) FILTER (WHERE state='sent'),
 count(*) FILTER (WHERE attempt>1), count(DISTINCT task_id), COALESCE(sum(input_tokens),0), COALESCE(sum(output_tokens),0)
 FROM chatgpt_plan_usage_ledger WHERE actor_subject=$1 AND `+window+`
 GROUP BY usage_day, account_id, route ORDER BY usage_day DESC, account_id, route`, actor, days)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var u ChatGPTPlanUsageDay
		if err := rows.Scan(&u.Day, &u.AccountID, &u.Route, &u.Requests, &u.Completed, &u.Failed, &u.Unfinished, &u.Retries, &u.Tasks, &u.InputTokens, &u.OutputTokens); err != nil {
			rows.Close()
			return nil, err
		}
		out.Days = append(out.Days, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = d.QueryContext(ctx, `SELECT task_id, account_id, model, route, count(*), count(*) FILTER (WHERE state='failed'),
 COALESCE(sum(input_tokens),0), COALESCE(sum(output_tokens),0), min(requested_at), max(requested_at),
 COALESCE(to_json(array_remove(array_agg(DISTINCT NULLIF(failure_kind,'')), NULL)), '[]')::text
 FROM chatgpt_plan_usage_ledger WHERE actor_subject=$1 AND `+window+`
 GROUP BY task_id, account_id, model, route ORDER BY max(requested_at) DESC LIMIT 500`, actor, days)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var u ChatGPTPlanUsageTask
		var kinds string
		if err := rows.Scan(&u.TaskID, &u.AccountID, &u.Model, &u.Route, &u.Requests, &u.Failed, &u.InputTokens, &u.OutputTokens, &u.First, &u.Last, &kinds); err != nil {
			rows.Close()
			return nil, err
		}
		u.FailureKinds = []string{}
		_ = json.Unmarshal([]byte(kinds), &u.FailureKinds)
		out.Tasks = append(out.Tasks, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := d.QueryRowContext(ctx, `SELECT ((now() AT TIME ZONE 'UTC')::date)::text,
 (SELECT count(*) FROM chatgpt_plan_usage_ledger WHERE route='live' AND usage_day=(now() AT TIME ZONE 'UTC')::date)`).Scan(&out.Today.Day, &out.Today.System); err != nil {
		return nil, err
	}
	rows, err = d.QueryContext(ctx, `SELECT account_id, count(*) FROM chatgpt_plan_usage_ledger
 WHERE route='live' AND usage_day=(now() AT TIME ZONE 'UTC')::date AND actor_subject=$1 GROUP BY account_id`, actor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, err
		}
		out.Today.Accounts[id] = n
	}
	return out, rows.Err()
}

// ChatGPTPlanLiveUsageToday is today's live request count of one account and
// of the whole database, for a check before a start or a resume.
func (d *DB) ChatGPTPlanLiveUsageToday(ctx context.Context, accountID int64) (account, system int, err error) {
	err = d.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE account_id=$1), count(*) FROM chatgpt_plan_usage_ledger
 WHERE route='live' AND usage_day=(now() AT TIME ZONE 'UTC')::date`, accountID).Scan(&account, &system)
	return account, system, err
}

// ChatGPTPlanShapeEvent is a run of consecutive stream events of one type.
type ChatGPTPlanShapeEvent struct {
	Type  string `json:"t"`
	Count int    `json:"n"`
	Bytes int64  `json:"b"`
}

// ChatGPTPlanResponseShape is what one response from the plan route looked
// like, without content: status, outcome, a fixed label and the event runs.
type ChatGPTPlanResponseShape struct {
	ID         int64                   `json:"id,omitempty"`
	TaskID     int64                   `json:"task_id"`
	AccountID  int64                   `json:"account_id"`
	Model      string                  `json:"model"`
	HTTPStatus int                     `json:"http_status"`
	Outcome    string                  `json:"outcome"`
	Label      string                  `json:"label"`
	EventCount int                     `json:"event_count"`
	TotalBytes int64                   `json:"total_bytes"`
	Events     []ChatGPTPlanShapeEvent `json:"events"`
	RecordedAt time.Time               `json:"recorded_at"`
}

var (
	planShapeLabel = regexp.MustCompile(`^[a-z0-9_.:-]{0,96}$`)
	planShapeType  = regexp.MustCompile(`^[a-z0-9_.]{1,96}$`)
)

// maxPlanShapeRuns bounds one stored shape. A response with more runs keeps
// the first ones and its totals.
const maxPlanShapeRuns = 512

// RecordChatGPTPlanResponseShape stores one shape. Anything that is not a
// plain label or event type is replaced by a fixed word, so the table cannot
// come to hold response text whatever the caller passes.
func (d *DB) RecordChatGPTPlanResponseShape(ctx context.Context, s ChatGPTPlanResponseShape) error {
	if s.TaskID <= 0 || s.AccountID <= 0 || (s.Outcome != "completed" && s.Outcome != "rejected" && s.Outcome != "failed") || s.HTTPStatus < 0 || s.HTTPStatus > 999 {
		return errors.New("invalid response shape")
	}
	if !planShapeLabel.MatchString(s.Label) {
		s.Label = "unlabelled"
	}
	events := make([]ChatGPTPlanShapeEvent, 0, len(s.Events))
	for _, e := range s.Events {
		if len(events) == maxPlanShapeRuns {
			break
		}
		if !planShapeType.MatchString(e.Type) {
			e.Type = "other"
		}
		if e.Count < 0 || e.Bytes < 0 {
			continue
		}
		events = append(events, e)
	}
	raw, err := json.Marshal(events)
	if err != nil {
		return err
	}
	if len(s.Model) > 128 {
		s.Model = s.Model[:128]
	}
	_, err = d.ExecContext(ctx, `INSERT INTO chatgpt_plan_response_shapes(task_id,account_id,model,http_status,outcome,label,event_count,total_bytes,events)
 VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9::jsonb)`, s.TaskID, s.AccountID, s.Model, s.HTTPStatus, s.Outcome, s.Label, s.EventCount, s.TotalBytes, string(raw))
	return err
}

// ChatGPTPlanResponseShapes lists the stored shapes of a task, oldest first.
func (d *DB) ChatGPTPlanResponseShapes(ctx context.Context, taskID int64) ([]ChatGPTPlanResponseShape, error) {
	rows, err := d.QueryContext(ctx, `SELECT id,task_id,account_id,model,http_status,outcome,label,event_count,total_bytes,events::text,recorded_at
 FROM chatgpt_plan_response_shapes WHERE task_id=$1 ORDER BY id`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ChatGPTPlanResponseShape{}
	for rows.Next() {
		var s ChatGPTPlanResponseShape
		var events string
		if err := rows.Scan(&s.ID, &s.TaskID, &s.AccountID, &s.Model, &s.HTTPStatus, &s.Outcome, &s.Label, &s.EventCount, &s.TotalBytes, &events, &s.RecordedAt); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(events), &s.Events)
		out = append(out, s)
	}
	return out, rows.Err()
}

// AcquireChatGPTPlanAccountAdmission takes the admission lock of a ChatGPT
// account and returns its release. Preparing, starting and resuming a live
// task read "what else does this account have in flight" and then act on the
// answer; under this lock the read and the act are one step for every panel
// process on the database. It waits for another holder until ctx ends. The
// lock is a transaction advisory lock on its own connection: it ends with the
// release, or with the connection if the process dies.
func (d *DB) AcquireChatGPTPlanAccountAdmission(ctx context.Context, accountID int64) (release func(), err error) {
	if accountID <= 0 {
		return nil, errors.New("invalid ChatGPT plan account ID")
	}
	tx, err := d.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock($1)`, int64(7337743000)+accountID); err != nil {
		_ = tx.Rollback()
		return nil, err
	}
	return func() { _ = tx.Rollback() }, nil
}
