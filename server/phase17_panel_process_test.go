package server

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/google/uuid"
)

// This is supplemental persisted-state recovery coverage using the actual
// cmd/artex executable, SIGKILL and a real runner. It is NOT the six live
// Engine.Run checkpoints: the production executable has no mock Plan admission
// seam. Never label seeded rows as actions executed by a model/worker.
func TestPhase17PanelProcessRecovery(t *testing.T) {
	binary := os.Getenv("ARTEX_PHASE17_PANEL_BINARY")
	if binary == "" {
		t.Skip("requires built panel, disposable PG, internal Podman network and real runner")
	}
	skipWithoutDSN(t)
	root := t.TempDir()
	m, err := NewManager(root, "")
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	ctx := t.Context()
	c := &db.ChatGPTPlanCredential{OwnerSubject: "ARTEX", ClientID: "oaiapp_p17_process_" + uuid.NewString(), Issuer: "https://auth.example", Subject: "fixture", Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := m.pg.SaveChatGPTPlanCredential(ctx, c); err != nil {
		t.Fatal(err)
	}
	defer m.pg.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, c.ID)
	p := &db.ChatGPTPlanModelProfile{Name: "p17-process-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: c.ID, Model: "fixture"}
	if err := m.pg.SaveChatGPTPlanModelProfile(ctx, p); err != nil {
		t.Fatal(err)
	}
	type state struct {
		task, approval int64
		status         string
	}
	var states []state
	for _, status := range []string{"pending", "denied", "allowed"} {
		task, err := m.pg.CreateTaskWithOptions("p17 process "+status, "synthetic", db.TaskCreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		defer m.pg.Exec(`DELETE FROM tasks WHERE id=$1`, task.ID)
		run := uuid.New()
		if err := m.pg.AuthorizeChatGPTPlanRun(ctx, run, "ARTEX", 1, p.ID, true, db.ChatGPTPlanSyntheticScope, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := m.pg.BindChatGPTPlanRunToTask(ctx, run, task.ID, "ARTEX", 1); err != nil {
			t.Fatal(err)
		}
		approval, err := m.pg.CreateInterceptPending(0, 0, strconv.FormatInt(task.ID, 10), "worker", "fixture_http_get", []byte(`{}`), "persisted-state fixture", nil)
		if err != nil {
			t.Fatal(err)
		}
		defer m.pg.Exec(`DELETE FROM intercept_pending WHERE id=$1`, approval)
		if status != "pending" {
			action := "deny"
			if status == "allowed" {
				action = "allow"
			}
			if _, err := m.pg.ResolveInterceptBy(approval, status, action, "fixture decision", "human", "ARTEX", "local"); err != nil {
				t.Fatal(err)
			}
		}
		if status == "allowed" {
			store := m.pg.Exploration(task.ExplorationID)
			intent, err := store.AddIntent(map[string]any{"summary": "uncertain synthetic action"}, 1, nil, "fixture")
			if err != nil {
				t.Fatal(err)
			}
			if token, err := store.ClaimIntentToken(intent, "fixture"); err != nil || token == "" {
				t.Fatal(err)
			}
			if err := m.pg.MarkChatGPTPlanSandboxDispatch(ctx, task.ID, task.ID, task.ExplorationID, intent); err != nil {
				t.Fatal(err)
			}
		}
		states = append(states, state{task.ID, approval, status})
	}
	dsn, _, err := db.DSN()
	if err != nil {
		t.Fatal(err)
	}
	hostURL, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	containerURL, err := url.Parse(os.Getenv("ARTEX_PHASE17_CONTAINER_DSN"))
	if err != nil || containerURL.Host == "" {
		t.Fatal("container DSN required")
	}
	containerURL.Path = hostURL.Path
	name := "artex-p17-recovery-" + uuid.NewString()[:8]
	command := func(args ...string) string {
		t.Helper()
		cctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
		defer cancel()
		b, err := exec.CommandContext(cctx, "podman", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("podman %s: %v %s", args[0], err, b)
		}
		return strings.TrimSpace(string(b))
	}
	keys := filepath.Join(root, "fixture-keys")
	if err := os.MkdirAll(keys, 0700); err != nil {
		t.Fatal(err)
	}
	command("run", "-d", "--name", name, "--network", os.Getenv("ARTEX_PHASE17_NETWORK"), "--entrypoint", "/app/artex",
		"-v", binary+":/app/artex:ro", "-v", root+":/app/data", "-v", keys+":/app/keys",
		"-e", "ARTEX_CONFIG=/app/phase17-absent.json", "-e", "ARTEX_JWT_KEY_DIR=/app/keys",
		"-e", "ARTEX_SECRET_KEY="+os.Getenv("ARTEX_SECRET_KEY"), "-e", "ARTEX_PG_DSN="+containerURL.String(),
		"-e", "ARTEX_DNS_RESOLVERS=off", "-e", "ARTEX_SANDBOX=required", "-e", "ARTEX_RUNNER_URL="+os.Getenv("ARTEX_PHASE17_RUNNER_URL"),
		"-e", "ARTEX_RUNNER_TOKEN=phase17-synthetic-runner", "docker.io/library/artex:local", "-addr", ":8787", "-data", "/app/data", "-proxy", "")
	defer command("rm", "-f", name)
	awaitReady := func() {
		t.Helper()
		deadline := time.Now().Add(35 * time.Second)
		for time.Now().Before(deadline) {
			b, err := exec.Command("podman", "exec", name, "curl", "-fsS", "--max-time", "1", "http://127.0.0.1:8787/api/health").CombinedOutput()
			if err == nil && strings.Contains(string(b), `"ok":true`) {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("panel failed readiness: %s", command("logs", name))
	}
	check := func() {
		for _, v := range states {
			detail, err := m.pg.GetInterceptDetail(v.approval)
			if err != nil || detail.Status != v.status {
				t.Fatalf("approval %d: %+v %v", v.approval, detail, err)
			}
			var paused bool
			if err := m.pg.QueryRow(`SELECT paused FROM tasks WHERE id=$1`, v.task).Scan(&paused); err != nil || !paused {
				t.Fatalf("task %d paused=%v %v", v.task, paused, err)
			}
			if held, err := m.pg.HasUnreconciledChatGPTPlanAction(ctx, v.task); err != nil || !held {
				t.Fatalf("task %d hold=%v %v", v.task, held, err)
			}
		}
	}
	awaitReady()
	check()
	first := command("inspect", name, "--format", "{{.State.Pid}}")
	command("kill", "--signal", "KILL", name)
	exit := command("wait", name)
	if exit != "137" {
		t.Fatalf("SIGKILL exit=%s", exit)
	}
	command("start", name)
	awaitReady()
	check()
	second := command("inspect", name, "--format", "{{.State.Pid}}")
	if first == second || first == "0" || second == "0" {
		t.Fatalf("process did not change: %s -> %s", first, second)
	}
	logs := command("logs", name)
	if !strings.Contains(logs, "self-test passed") || !strings.Contains(logs, "connected to artex-runner") {
		t.Fatal("isolation or runner health not established")
	}
	t.Logf("actual cmd/artex PID %s -> SIGKILL exit %s -> PID %s; preserved pending/denied/allowed decisions and recovery holds for %v", first, exit, second, fmt.Sprint(states))
}
