package server

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/google/uuid"
)

// TestPhase18ABrowserFixture prepares, with the shipped binary and its
// embedded production frontend, the state an operator meets on the recovery
// page: a guarded task of the signed-in account held over an action of
// uncertain outcome, a guarded task of another account, and an ordinary task.
// It then keeps the panel running until the file named by
// ARTEX_PHASE18_BROWSER + ".done" appears, so a browser can be driven against
// it. It asserts nothing about the page itself; see PHASE18_VALIDATION.md.
func TestPhase18ABrowserFixture(t *testing.T) {
	out := os.Getenv("ARTEX_PHASE18_BROWSER")
	if out == "" {
		t.Skip("set ARTEX_PHASE18_BROWSER to a file path to hold a panel open for a browser")
	}
	h := newP17eHarness(t)
	sc := h.scenario(t, "browser")
	if !sc.shipped() {
		t.Skip("the browser fixture needs the shipped binary (ARTEX_PHASE18_PANEL_BINARY)")
	}
	p, _ := sc.toUncertain(p17eChildConfig{})
	ctx := t.Context()

	// Another account's credential. It is never used, so its token columns
	// hold placeholders instead of encrypted secrets.
	var credID int64
	if err := h.pg.QueryRowContext(ctx, `INSERT INTO chatgpt_plan_credentials(client_id,issuer,subject,scopes,access_token,refresh_token,id_token,token_type,expires_at,owner_subject)
 VALUES($1,'https://auth.example','fixture','openid resource.invoke chatgpt.tokens.use.direct','synthetic','synthetic','synthetic','Bearer',now()+interval '1 hour','someone-else') RETURNING id`,
		"oaiapp_p18_"+uuid.NewString()).Scan(&credID); err != nil {
		t.Fatal(err)
	}
	profile := &db.ChatGPTPlanModelProfile{Name: "p18-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: credID, Model: "fixture"}
	if err := h.pg.SaveChatGPTPlanModelProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	other, err := h.pg.CreateTaskWithOptions("task of another account", "synthetic", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	run := uuid.New()
	if err := h.pg.AuthorizeChatGPTPlanRun(ctx, run, "someone-else", 1, profile.ID, true, db.ChatGPTPlanSyntheticScope, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := h.pg.BindChatGPTPlanRunToTask(ctx, run, other.ID, "someone-else", 1); err != nil {
		t.Fatal(err)
	}
	plain, err := h.pg.CreateTaskWithOptions("ordinary task", "synthetic", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var database string
	if err := h.pg.QueryRowContext(ctx, `SELECT current_database()`).Scan(&database); err != nil {
		t.Fatal(err)
	}
	info, _ := json.MarshalIndent(map[string]any{
		"url": p.ready.URL, "username": "ARTEX", "password": p18aPassword, "jwt": p.ready.JWT, "pid": p.pid,
		"task": sc.state().TaskID, "other_owner_task": other.ID, "plain_task": plain.ID, "database": database,
	}, "", " ")
	if err := os.WriteFile(out, info, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Logf("panel held open for the browser: %s", info)
	deadline := time.Now().Add(50 * time.Minute)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(out + ".done"); err == nil {
			sc.log("state when the browser session ended", sc.snap())
			return
		}
		time.Sleep(time.Second)
	}
	t.Fatal("the browser session did not finish in time")
}
