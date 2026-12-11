package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidence"
	"github.com/Autumn-27/artex/traffic"
	"github.com/google/uuid"
)

// executionCaptureProxyImage is the egress proxy image built from this tree.
// The proxy must drain in-flight capture deliveries on SIGTERM for a capture
// session to be sealed, which images built before Phase 17D do not.
const executionCaptureProxyImage = "artex-egress-proxy:phase18d"

var podmanSecret struct {
	once sync.Once
	dir  string
	err  error
}

// podmanSecretDir is one key directory for every Podman test of this process.
// The first InitSecrets on a fresh database seals seeded rows with its key, so
// tests sharing the disposable database must share the key.
func podmanSecretDir(t *testing.T) string {
	t.Helper()
	podmanSecret.once.Do(func() { podmanSecret.dir, podmanSecret.err = os.MkdirTemp("", "artex-podman-secret-") })
	if podmanSecret.err != nil {
		t.Fatal(podmanSecret.err)
	}
	return podmanSecret.dir
}

// TestExecutionCaptureLineagePodman drives the actual cmd/artex-runner binary,
// rootless Podman workers, the scoped egress proxy, the private Unix ingest,
// the traffic index and PostgreSQL. Only the model is absent: the steps the
// engine performs around a guarded action (journal, approval, admission,
// session record) are issued here through the same database functions.
func TestExecutionCaptureLineagePodman(t *testing.T) {
	binary := os.Getenv("ARTEX_PHASE17_RUNNER_BINARY")
	dsn := os.Getenv("ARTEX_PG_DSN")
	if binary == "" || dsn == "" || os.Getenv("ARTEX_SANDBOX_DOCKER_TEST") != "1" {
		t.Skip("requires built runner, disposable PostgreSQL, rootless Podman and isolated target IP")
	}
	ip := os.Getenv("ARTEX_SANDBOX_TEST_TARGET_IP")
	if parsed := net.ParseIP(ip); parsed == nil || parsed.IsLoopback() {
		t.Fatal("isolated target address required")
	}
	ctx := t.Context()

	// Synthetic target: counts every path, can hold one path open.
	var mu sync.Mutex
	hits := map[string]int{}
	hold := make(chan struct{})
	holdReached := make(chan string, 8)
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(hold) }) }
	defer release()
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		if strings.HasPrefix(r.URL.Path, "/hold-") {
			holdReached <- r.URL.Path
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		fmt.Fprint(w, "PHASE17D_SYNTHETIC_REPLY:"+r.URL.Path)
	}))
	target.Listener = ln
	target.Start()
	defer target.Close()
	hitCount := func(path string) int { mu.Lock(); defer mu.Unlock(); return hits[path] }

	root := t.TempDir()
	for _, dir := range []string{root, filepath.Join(root, "tasks"), filepath.Join(root, "egress-audit")} {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(dir, 0o777); err != nil {
			t.Fatal(err)
		}
	}

	pg, err := db.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// Registered first so it runs after every other cleanup of this test.
	t.Cleanup(func() { pg.Close() })
	if err := pg.InitSecrets(podmanSecretDir(t)); err != nil {
		t.Fatal(err)
	}
	credential := &db.ChatGPTPlanCredential{OwnerSubject: "ARTEX", ClientID: "oaiapp_p17d_" + uuid.NewString(), Issuer: "https://auth.example", Subject: "fixture",
		Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := pg.SaveChatGPTPlanCredential(ctx, credential); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, credential.ID) })
	profile := &db.ChatGPTPlanModelProfile{Name: "p17d-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: credential.ID, Model: "fixture"}
	if err := pg.SaveChatGPTPlanModelProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}

	// Runner process.
	port, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := port.Addr().String()
	port.Close()
	const token = "phase17-synthetic-runner"
	client := NewClient("http://"+addr, token)
	var running *exec.Cmd
	startRunner := func() int {
		t.Helper()
		cmd := exec.Command(binary)
		cmd.Env = append(os.Environ(), "ARTEX_RUNNER_ADDR="+addr, "ARTEX_RUNNER_TOKEN="+token, "ARTEX_RUNNER_BACKEND=docker",
			"DOCKER_HOST=unix://"+os.Getenv("ARTEX_SANDBOX_TEST_SOCKET"), "ARTEX_WORKER_IMAGE="+DefaultWorkerImage,
			"ARTEX_EGRESS_PROXY_IMAGE="+executionCaptureProxyImage,
			"ARTEX_WORKSPACE_ROOT="+filepath.Join(root, "tasks"), "ARTEX_HOST_WORKSPACE_ROOT="+filepath.Join(root, "tasks"),
			"ARTEX_AUDIT_ROOT="+filepath.Join(root, "egress-audit"), "ARTEX_HOST_AUDIT_ROOT="+filepath.Join(root, "egress-audit"),
			"ARTEX_RUNNER_EXECUTION_DB="+filepath.Join(root, "ledger", "executions.sqlite"),
			"ARTEX_TASK_NET_PREFIX=artex-p17d-task-", "ARTEX_EGRESS_NET=artex-p17d-egress")
		logFile, err := os.CreateTemp(root, "runner-*.log")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { logFile.Close() })
		cmd.Stdout, cmd.Stderr = logFile, logFile
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		running = cmd
		for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
			hctx, cancel := context.WithTimeout(ctx, time.Second)
			health, err := client.Health(hctx)
			cancel()
			if err == nil && health.OK {
				return cmd.Process.Pid
			}
		}
		raw, _ := os.ReadFile(logFile.Name())
		t.Fatalf("runner did not become ready: %s", raw)
		return 0
	}
	killRunner := func() {
		t.Helper()
		if err := running.Process.Kill(); err != nil {
			t.Fatal(err)
		}
		_ = running.Wait()
		if ws, ok := running.ProcessState.Sys().(syscall.WaitStatus); !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
			t.Fatalf("runner did not die from SIGKILL: %v", running.ProcessState)
		}
		running = nil
	}
	var taskIDs []string
	defer func() {
		if running != nil {
			cctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			for _, id := range taskIDs {
				_, _ = client.Delete(cctx, id)
			}
			cancel()
			_ = running.Process.Kill()
			_ = running.Wait()
		}
	}()
	firstPID := startRunner()

	// Panel side: traffic index and the private ingest. Identity comes only
	// from the runner's answer to the proxy capability.
	trafficDir := filepath.Join(root, "traffic")
	tr, err := traffic.Open(trafficDir, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { tr.Close() }()
	socket := filepath.Join(root, "egress-ingest", "ingest.sock")
	var lineageErrors atomic.Int32
	serveIngest := func() net.Listener {
		t.Helper()
		l, err := tr.ServeScopedSessionIngest(socket, func(c context.Context, capability string) (traffic.ScopedLease, error) {
			lease, err := client.ValidateCaptureSession(c, capability)
			return traffic.ScopedLease{TaskID: lease.TaskID, ExecutionID: lease.ExecutionID}, err
		}, func(c context.Context, lease traffic.ScopedLease, exchangeID, digest string, complete bool) error {
			err := pg.RecordChatGPTPlanExecutionCapture(c, lease.TaskID, lease.ExecutionID, exchangeID, digest, complete)
			if err != nil {
				lineageErrors.Add(1)
			}
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return l
	}
	ingest := serveIngest()
	defer func() { ingest.Close() }()
	evidenceDir := filepath.Join(root, "evidence")

	type planTask struct {
		task *db.Task
		id   string
	}
	newTask := func(name string) planTask {
		t.Helper()
		task, err := pg.CreateTaskWithOptions("p17d "+name, "isolated synthetic target", db.TaskCreateOptions{})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pg.DeleteFindingsByTask(task.ID); pg.DeleteTask(task.ID) })
		run := uuid.New()
		if err := pg.AuthorizeChatGPTPlanRun(ctx, run, "ARTEX", 1, profile.ID, true, db.ChatGPTPlanSyntheticScope, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if err := pg.BindChatGPTPlanRunToTask(ctx, run, task.ID, "ARTEX", 1); err != nil {
			t.Fatal(err)
		}
		id := strconv.FormatInt(task.ID, 10)
		taskIDs = append(taskIDs, id)
		for _, dir := range []string{filepath.Join(root, "tasks", id), filepath.Join(root, "egress-audit", id)} {
			if err := os.MkdirAll(dir, 0o777); err != nil {
				t.Fatal(err)
			}
			_ = os.Chmod(dir, 0o777)
		}
		return planTask{task: task, id: id}
	}
	type action struct {
		pt      planTask
		intent  int64
		req     ExecRequest
		receipt ExecutionReceipt
	}
	// admit performs everything the engine does before it asks the runner to
	// start: journal, human approval, runner reservation, admission, call edge.
	admit := func(pt planTask, command string) action {
		t.Helper()
		store := pg.Exploration(pt.task.ExplorationID)
		intent, err := store.AddIntent(map[string]any{"summary": "synthetic GET " + uuid.NewString()}, 1, nil, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		if claim, err := store.ClaimIntentToken(intent, "worker"); err != nil || claim == "" {
			t.Fatalf("claim intent: %q %v", claim, err)
		}
		if err := pg.MarkChatGPTPlanSandboxDispatch(ctx, pt.task.ID, pt.task.ID, pt.task.ExplorationID, intent); err != nil {
			t.Fatal(err)
		}
		toolUse := "call_" + uuid.NewString()
		approval, err := pg.CreateInterceptPending(0, 0, pt.id, "worker", "Bash", []byte(`{}`), "fixture approval",
			&db.InterceptAudit{RunID: "run-" + uuid.NewString(), ToolUseID: toolUse, Correlation: "exact", InputDigest: strings.Repeat("c", 64)})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { pg.Exec(`DELETE FROM intercept_pending WHERE id=$1`, approval) })
		if ok, err := pg.ResolveInterceptBy(approval, "allowed", "allow", "fixture decision", "human", "ARTEX", "local"); err != nil || !ok {
			t.Fatalf("approval: %v %v", ok, err)
		}
		req := ExecRequest{Argv: []string{"bash", "-c", command}, Workdir: "/workspace", TimeoutMS: 60000, ScopeCIDRs: []string{ip + "/32"}}
		if err := ValidateExecRequest(&req); err != nil {
			t.Fatal(err)
		}
		receipt, err := client.ReserveExecution(ctx, pt.id, fmt.Sprintf("plan-intent-%d", intent), req)
		if err != nil {
			t.Fatal(err)
		}
		digest, err := ExecRequestDigest(req)
		if err != nil {
			t.Fatal(err)
		}
		if err := pg.BindChatGPTPlanRunnerAdmission(ctx, pt.task.ID, intent, receipt.ID, digest, 1); err != nil {
			t.Fatal(err)
		}
		if bound, err := pg.BindChatGPTPlanActionCall(ctx, pt.task.ID, intent, toolUse); err != nil || !bound {
			t.Fatalf("tool call edge: %v %v", bound, err)
		}
		return action{pt: pt, intent: intent, req: req, receipt: receipt}
	}
	recordSession := func(a action, session *CaptureSession) {
		t.Helper()
		if session == nil || session.ExecutionID != a.receipt.ID || !session.Exclusive || !session.Sealed {
			t.Fatalf("execution %s has no exclusive sealed capture session: %+v", a.receipt.ID, session)
		}
		if err := pg.RecordChatGPTPlanExecutionSession(ctx, a.pt.task.ID, a.intent, a.receipt.ID, session.WorkerID, session.ProxyID, session.Exclusive, session.Sealed); err != nil {
			t.Fatal(err)
		}
	}
	finish := func(a action) {
		t.Helper()
		if _, err := pg.Exec(`UPDATE exploration_nodes SET state='done' WHERE id=$1`, a.intent); err != nil {
			t.Fatal(err)
		}
	}
	run := func(a action) ExecResponse {
		t.Helper()
		resp, err := client.StartExecution(ctx, a.pt.id, a.receipt.ID, a.req)
		if err != nil {
			t.Fatalf("execution %s: %v", a.receipt.ID, err)
		}
		recordSession(a, resp.CaptureSession)
		return resp
	}
	type captured struct {
		id, url, execution string
		complete           bool
	}
	capturesOf := func(execution string) []captured {
		t.Helper()
		rows, err := pg.Query(`SELECT exchange_id,complete FROM chatgpt_plan_execution_captures WHERE execution_id=$1 ORDER BY exchange_id`, execution)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []captured
		for rows.Next() {
			c := captured{execution: execution}
			if err := rows.Scan(&c.id, &c.complete); err != nil {
				t.Fatal(err)
			}
			out = append(out, c)
		}
		for i := range out {
			owner, scoped, err := tr.ScopedOwner(ctx, out[i].id)
			if err != nil || !scoped || owner.ExecutionID != execution || owner.Complete != out[i].complete {
				t.Fatalf("traffic index disagrees about %s: %+v scoped=%v err=%v", out[i].id, owner, scoped, err)
			}
			request, _, err := tr.Get(out[i].id)
			if err != nil {
				t.Fatal(err)
			}
			out[i].url = strings.SplitN(request, "\n", 2)[0]
		}
		return out
	}
	curl := func(paths ...string) string {
		var parts []string
		for _, p := range paths {
			parts = append(parts, "curl -fsS -m 20 "+target.URL+p)
		}
		return strings.Join(parts, " && ")
	}
	recordFinding := func(pt planTask, exchange string) (*db.RecordedFinding, error) {
		store := evidence.New(pg, tr, evidenceDir).AutomatedFor(pt.task.ID)
		recorded, err := store.Record(ctx, db.RecordFindingInput{TaskID: pt.task.ID, ExplorationID: pt.task.ExplorationID, Worker: "phase17d", VulnClass: "TEST",
			Name: "Synthetic HTTP finding " + uuid.NewString(), Severity: "low", Summary: "isolated test"}, []db.TrafficRef{{TrafficID: exchange, Role: "proof"}})
		if err == nil {
			// Runs before the task cleanup; the finding goes first, then its snapshot.
			t.Cleanup(func() {
				pg.Exec(`DELETE FROM findings WHERE id=$1`, recorded.FindingID)
				for _, binding := range recorded.Traffic.Bindings {
					pg.Exec(`DELETE FROM traffic_evidence_snapshots WHERE id=$1`, binding.Snapshot.ID)
				}
			})
		}
		return recorded, err
	}
	verify := func(finding int64) error {
		return pg.SetFindingVerification(finding, db.VerificationVerified, 3, "synthetic quote")
	}

	// ---- 1, 2: two executions of one task produce distinguishable captures,
	// each linked to its actual runner execution. The first also leaves a
	// detached process behind that tries to reach the target later.
	taskA := newTask("A")
	a1 := admit(taskA, curl("/a1")+" && (setsid bash -c 'sleep 4; curl -sS -m 5 "+target.URL+"/late' </dev/null >/dev/null 2>&1 &)")
	respA1 := run(a1)
	if !strings.Contains(respA1.Stdout, "PHASE17D_SYNTHETIC_REPLY:/a1") {
		t.Fatalf("first execution output: %+v", respA1)
	}
	// An ordinary command of the same task issued while a session is open must
	// wait for it and must not be attributed to it.
	finish(a1)
	a2 := admit(taskA, curl("/a2"))
	legacyDone := make(chan error, 1)
	a2Started := make(chan struct{})
	go func() {
		<-a2Started
		res, err := client.Exec(ctx, taskA.id, ExecRequest{Argv: []string{"bash", "-c", curl("/legacy")}, Workdir: "/workspace", TimeoutMS: 30000, ScopeCIDRs: []string{ip + "/32"}})
		if err == nil && res.ExitCode != 0 {
			err = fmt.Errorf("legacy command: %+v", res)
		}
		legacyDone <- err
	}()
	close(a2Started)
	respA2 := run(a2)
	if err := <-legacyDone; err != nil {
		t.Fatal(err)
	}
	time.Sleep(5 * time.Second) // the detached process of a1 would have fired by now
	capA1, capA2 := capturesOf(a1.receipt.ID), capturesOf(a2.receipt.ID)
	if len(capA1) != 1 || len(capA2) != 1 || !strings.Contains(capA1[0].url, " /a1 ") || !strings.Contains(capA2[0].url, " /a2 ") || capA1[0].id == capA2[0].id {
		t.Fatalf("captures not execution-specific: a1=%+v a2=%+v", capA1, capA2)
	}
	for _, pair := range []struct {
		a    action
		resp ExecResponse
	}{{a1, respA1}, {a2, respA2}} {
		receipt, err := client.Execution(ctx, pair.a.pt.id, pair.a.receipt.ID)
		if err != nil || receipt.State != "completed" || !receipt.CaptureExclusive || !receipt.CaptureSealed ||
			receipt.ProxyID != pair.resp.CaptureSession.ProxyID || receipt.WorkerID != pair.resp.CaptureSession.WorkerID {
			t.Fatalf("runner receipt does not match session: %+v %v", receipt, err)
		}
	}
	if respA1.CaptureSession.ProxyID == respA2.CaptureSession.ProxyID || respA1.CaptureSession.WorkerID == respA2.CaptureSession.WorkerID {
		t.Fatal("executions shared a proxy or worker instance")
	}
	// Neither the ordinary command nor the detached process is attributed to
	// an execution, whatever became of their requests.
	var foreign int
	if err := pg.QueryRow(`SELECT count(*) FROM chatgpt_plan_execution_captures WHERE task_id=$1`, taskA.task.ID).Scan(&foreign); err != nil || foreign != 2 {
		t.Fatalf("task A has %d execution captures, want exactly 2 (%v)", foreign, err)
	}
	all, err := tr.Search(ip, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	var legacySeen bool
	for _, row := range all {
		owner, _, _ := tr.ScopedOwner(ctx, row.ID)
		if strings.HasSuffix(row.URL, "/legacy") {
			legacySeen = true
			if owner.TaskID != taskA.id || owner.ExecutionID != "" {
				t.Fatalf("ordinary command attributed to an execution: %+v", owner)
			}
		}
		if strings.HasSuffix(row.URL, "/late") && owner.ExecutionID != "" {
			t.Fatalf("detached process attributed to an execution: %+v", owner)
		}
	}
	if !legacySeen || hitCount("/legacy") != 1 {
		t.Fatalf("ordinary command was not served through the task proxy: seen=%v hits=%d", legacySeen, hitCount("/legacy"))
	}
	if hitCount("/late") != 0 {
		t.Fatalf("detached process of a sealed execution reached the target %d time(s)", hitCount("/late"))
	}

	// The owning task verifies a finding bound to its own execution's exchange.
	findingA1, err := recordFinding(taskA, capA1[0].id)
	if err != nil {
		t.Fatal(err)
	}
	store := evidence.New(pg, tr, evidenceDir)
	if err := store.ExecutionCaptureConsistent(ctx, capA1[0].id); err != nil {
		t.Fatal(err)
	}
	if err := verify(findingA1.FindingID); err != nil {
		t.Fatalf("complete lineage did not verify: %v", err)
	}

	// ---- 3, 5: an execution cannot claim another execution's exchange, and
	// forged identifiers are rejected at every entry point.
	if err := pg.RecordChatGPTPlanExecutionCapture(ctx, taskA.id, a2.receipt.ID, capA1[0].id, strings.Repeat("d", 64), true); !errors.Is(err, db.ErrChatGPTPlanLineage) {
		t.Fatalf("execution a2 claimed a1's exchange: %v", err)
	}
	if _, _, err := tr.RecordScopedLease(ctx, traffic.ScopedLease{TaskID: taskA.id, ExecutionID: a2.receipt.ID}, traffic.ScopedExchange{ID: capA1[0].id, Method: "GET", URL: target.URL + "/a1", Status: 200, Complete: true}); err == nil {
		t.Fatal("traffic index re-attributed an exchange")
	}
	if stored, _, _ := pg.ChatGPTPlanExecutionCapture(ctx, capA1[0].id); stored.ExecutionID != a1.receipt.ID {
		t.Fatalf("exchange owner changed: %+v", stored)
	}
	var forged [32]byte
	_, _ = rand.Read(forged[:])
	if _, err := client.ValidateCaptureSession(ctx, hex.EncodeToString(forged[:])); err == nil {
		t.Fatal("runner resolved a forged capture capability")
	}
	ingestClient := &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DialContext: func(c context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(c, "unix", socket)
	}}}
	post := func(capability, body string, headers map[string]string) int {
		t.Helper()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://capture.local/exchange", bytes.NewReader([]byte(body)))
		req.Header.Set("Authorization", "Bearer "+capability)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := ingestClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	forgedExchange := `{"id":"scoped-` + strings.Repeat("ab", 16) + `","method":"GET","url":"` + target.URL + `/forged","status":200,"complete":true}`
	if code := post(hex.EncodeToString(forged[:]), forgedExchange, map[string]string{"X-Execution-ID": a1.receipt.ID, "X-Task-ID": taskA.id}); code != http.StatusUnauthorized {
		t.Fatalf("forged capability with identity headers: HTTP %d", code)
	}
	if code := post(a1.receipt.ID, forgedExchange, nil); code != http.StatusUnauthorized {
		t.Fatalf("execution id used as capability: HTTP %d", code)
	}
	if _, err := client.StartExecution(ctx, taskA.id, uuid.NewString(), a1.req); err == nil {
		t.Fatal("runner started a forged execution id")
	}
	if _, err := client.StartExecution(ctx, taskA.id, a1.receipt.ID, a1.req); err == nil {
		t.Fatal("completed execution started again")
	}

	// ---- 4, 8: two tasks capture concurrently without mixing, and task B
	// cannot use task A's exchange.
	finish(a2)
	taskB := newTask("B")
	a3 := admit(taskA, curl("/a3-1", "/a3-2", "/a3-3"))
	b1 := admit(taskB, curl("/b1-1", "/b1-2", "/b1-3"))
	var wg sync.WaitGroup
	results := make([]ExecResponse, 2)
	startErrs := make([]error, 2)
	for i, a := range []action{a3, b1} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i], startErrs[i] = client.StartExecution(ctx, a.pt.id, a.receipt.ID, a.req)
		}()
	}
	wg.Wait()
	for i, a := range []action{a3, b1} {
		if startErrs[i] != nil {
			t.Fatal(startErrs[i])
		}
		recordSession(a, results[i].CaptureSession)
	}
	for _, c := range []struct {
		a      action
		prefix string
	}{{a3, " /a3-"}, {b1, " /b1-"}} {
		got := capturesOf(c.a.receipt.ID)
		if len(got) != 3 {
			t.Fatalf("execution %s captured %d exchanges, want 3: %+v", c.a.receipt.ID, len(got), got)
		}
		for _, exchange := range got {
			if !strings.Contains(exchange.url, c.prefix) || !exchange.complete {
				t.Fatalf("concurrent captures mixed: execution %s holds %+v", c.a.receipt.ID, exchange)
			}
		}
	}
	if _, err := recordFinding(taskB, capA1[0].id); err == nil {
		t.Fatal("task B bound task A's exchange as evidence")
	}
	capB1 := capturesOf(b1.receipt.ID)
	findingB1, err := recordFinding(taskB, capB1[0].id)
	if err != nil {
		t.Fatal(err)
	}
	if err := verify(findingB1.FindingID); err != nil {
		t.Fatalf("task B could not verify its own lineage: %v", err)
	}

	// ---- 6: an incomplete capture cannot verify a finding.
	finish(a3)
	a4 := admit(taskA, "curl -fsS -m 20 '"+target.URL+"/a4?secret=1'")
	run(a4)
	capA4 := capturesOf(a4.receipt.ID)
	if len(capA4) != 1 || capA4[0].complete {
		t.Fatalf("query-bearing request was not captured as incomplete: %+v", capA4)
	}
	if _, err := recordFinding(taskA, capA4[0].id); err == nil {
		t.Fatal("incomplete capture accepted as finding evidence")
	}
	unbound, err := evidence.New(pg, tr, evidenceDir).AutomatedFor(taskA.task.ID).Record(ctx, db.RecordFindingInput{TaskID: taskA.task.ID, ExplorationID: taskA.task.ExplorationID,
		Worker: "phase17d", VulnClass: "TEST", Name: "unbound " + uuid.NewString(), Severity: "low", Summary: "isolated test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := verify(unbound.FindingID); err == nil || !strings.Contains(err.Error(), db.PlanProvenanceBlockedReason) {
		t.Fatalf("finding without complete capture verified: %v", err)
	}

	// ---- 8b: a request with a screened query string and form body is
	// captured whole and can verify a finding; the stored request shows both.
	finish(a4)
	a5 := admit(taskA, "curl -fsS -m 20 -d 'name=alice&text=hello' '"+target.URL+"/a5?id=7&sort=name'")
	run(a5)
	capA5 := capturesOf(a5.receipt.ID)
	if len(capA5) != 1 || !capA5[0].complete {
		head, _, _ := tr.Get(capA5[0].id)
		t.Fatalf("screened query and body were not captured as complete: %+v\nstored request:\n%s", capA5, head)
	}
	storedReq, _, err := tr.Get(capA5[0].id)
	if err != nil || !strings.Contains(storedReq, "/a5?id=7&sort=name") || !strings.Contains(storedReq, "name=alice&text=hello") {
		t.Fatalf("stored request lacks its query or body: %q %v", storedReq, err)
	}
	findingA5, err := recordFinding(taskA, capA5[0].id)
	if err != nil {
		t.Fatalf("complete query-bearing capture refused as evidence: %v", err)
	}
	if err := verify(findingA5.FindingID); err != nil {
		t.Fatalf("finding on a query-bearing capture did not verify: %v", err)
	}
	// A credential-bearing body keeps the exchange incomplete.
	finish(a5)
	a6 := admit(taskA, "curl -fsS -m 20 -d 'user=a&password=hunter2' '"+target.URL+"/a6'")
	run(a6)
	capA6 := capturesOf(a6.receipt.ID)
	if len(capA6) != 1 || capA6[0].complete {
		t.Fatalf("credential-bearing body was captured as complete: %+v", capA6)
	}
	if leaked, _, _ := tr.Get(capA6[0].id); strings.Contains(leaked, "hunter2") {
		t.Fatal("a refused request body was stored")
	}
	if _, err := recordFinding(taskA, capA6[0].id); err == nil {
		t.Fatal("incomplete capture accepted as finding evidence")
	}

	// ---- 9: cancellation and revocation.
	finish(a6)
	cancelled := admit(taskA, curl("/cancelled"))
	if receipt, err := client.CancelExecution(ctx, taskA.id, cancelled.receipt.ID); err != nil || receipt.State != "not_executed" {
		t.Fatalf("cancel: %+v %v", receipt, err)
	}
	if _, err := client.StartExecution(ctx, taskA.id, cancelled.receipt.ID, cancelled.req); err == nil {
		t.Fatal("cancelled execution started")
	}
	if hitCount("/cancelled") != 0 || len(capturesOf(cancelled.receipt.ID)) != 0 {
		t.Fatal("cancelled execution produced traffic or captures")
	}
	// Killing the task while its execution holds a request open revokes the
	// session capability: the response that completes afterwards is not captured.
	taskC := newTask("C")
	c1 := admit(taskC, curl("/hold-c1"))
	c1Done := make(chan error, 1)
	go func() { _, err := client.StartExecution(ctx, taskC.id, c1.receipt.ID, c1.req); c1Done <- err }()
	select {
	case <-holdReached:
	case err := <-c1Done:
		t.Fatalf("execution ended before reaching the target: %v", err)
	case <-time.After(60 * time.Second):
		t.Fatal("held request did not reach the target")
	}
	if _, err := client.Kill(ctx, taskC.id); err != nil {
		t.Fatal(err)
	}
	// ---- 7: process interruption. Task D holds a request open while the
	// runner is killed; the held responses are released only afterwards.
	taskD := newTask("D")
	d1 := admit(taskD, curl("/hold-d1"))
	d1Done := make(chan error, 1)
	go func() { _, err := client.StartExecution(ctx, taskD.id, d1.receipt.ID, d1.req); d1Done <- err }()
	select {
	case <-holdReached:
	case err := <-d1Done:
		t.Fatalf("execution ended before reaching the target: %v", err)
	case <-time.After(60 * time.Second):
		t.Fatal("held request did not reach the target")
	}
	killRunner()
	release()
	for _, done := range []chan error{c1Done, d1Done} {
		select {
		case <-done:
		case <-time.After(90 * time.Second):
			t.Fatal("interrupted execution call did not return")
		}
	}
	time.Sleep(4 * time.Second) // let the orphaned proxies attempt their deliveries
	// The traffic index is closed and reopened as well.
	ingest.Close()
	if err := tr.Close(); err != nil {
		t.Fatal(err)
	}
	if tr, err = traffic.Open(trafficDir, "127.0.0.1:0"); err != nil {
		t.Fatal(err)
	}
	ingest = serveIngest()
	secondPID := startRunner()
	if secondPID == firstPID {
		t.Fatal("runner PID did not change")
	}
	for _, interrupted := range []action{c1, d1} {
		if got := capturesOf(interrupted.receipt.ID); len(got) != 0 {
			t.Fatalf("revoked or interrupted execution %s kept captures: %+v", interrupted.receipt.ID, got)
		}
	}
	receiptD, err := client.Execution(ctx, taskD.id, d1.receipt.ID)
	if err != nil || receiptD.State != "started" || receiptD.CaptureExclusive || receiptD.CaptureSealed {
		t.Fatalf("interrupted execution receipt: %+v %v", receiptD, err)
	}
	if _, err := client.StartExecution(ctx, taskD.id, d1.receipt.ID, d1.req); err == nil {
		t.Fatal("interrupted execution replayed")
	}
	if err := pg.RecordChatGPTPlanExecutionSession(ctx, taskD.task.ID, d1.intent, d1.receipt.ID, "", "", false, false); !errors.Is(err, db.ErrChatGPTPlanLineage) {
		t.Fatalf("session recorded for an interrupted execution: %v", err)
	}
	interruptedFinding, err := evidence.New(pg, tr, evidenceDir).AutomatedFor(taskD.task.ID).Record(ctx, db.RecordFindingInput{TaskID: taskD.task.ID, ExplorationID: taskD.task.ExplorationID,
		Worker: "phase17d", VulnClass: "TEST", Name: "interrupted " + uuid.NewString(), Severity: "low", Summary: "isolated test"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := verify(interruptedFinding.FindingID); err == nil {
		t.Fatal("finding of an interrupted execution verified")
	}
	// Completed lineage survived the runner kill and the traffic index restart:
	// the persisted receipt still carries the session statement, both stores
	// still agree, and the recorded verification still stands.
	for _, a := range []action{a1, a2, a3, b1} {
		receipt, err := client.Execution(ctx, a.pt.id, a.receipt.ID)
		if err != nil || receipt.State != "completed" || !receipt.CaptureExclusive || !receipt.CaptureSealed {
			t.Fatalf("receipt after restart: %+v %v", receipt, err)
		}
		for _, exchange := range capturesOf(a.receipt.ID) {
			if err := evidence.New(pg, tr, evidenceDir).ExecutionCaptureConsistent(ctx, exchange.id); err != nil {
				t.Fatalf("lineage inconsistent after restart for %s: %v", exchange.id, err)
			}
		}
	}
	for _, finding := range []int64{findingA1.FindingID, findingB1.FindingID} {
		if complete, err := pg.FindingPlanLineageComplete(ctx, finding); err != nil || !complete {
			t.Fatalf("lineage of finding %d after restart: %v %v", finding, complete, err)
		}
	}
	// A session statement is reconstructed only from the runner's persisted
	// receipt, never asserted: a second, identical record is accepted.
	receiptB, _ := client.Execution(ctx, taskB.id, b1.receipt.ID)
	if err := pg.RecordChatGPTPlanExecutionSession(ctx, taskB.task.ID, b1.intent, receiptB.ID, receiptB.WorkerID, receiptB.ProxyID, receiptB.CaptureExclusive, receiptB.CaptureSealed); err != nil {
		t.Fatalf("receipt after restart disagrees with the recorded session: %v", err)
	}
	// Revoking consent stops further guarded actions of the task.
	if _, err := pg.Exec(`UPDATE chatgpt_plan_run_authorizations SET revoked_at=now() WHERE task_id=$1`, taskB.task.ID); err != nil {
		t.Fatal(err)
	}
	finish(b1)
	storeB := pg.Exploration(taskB.task.ExplorationID)
	revokedIntent, err := storeB.AddIntent(map[string]any{"summary": "after revocation"}, 1, nil, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	if claim, err := storeB.ClaimIntentToken(revokedIntent, "worker"); err != nil || claim == "" {
		t.Fatal(err)
	}
	if err := pg.MarkChatGPTPlanSandboxDispatch(ctx, taskB.task.ID, taskB.task.ID, taskB.task.ExplorationID, revokedIntent); err == nil {
		t.Fatal("revoked consent admitted a new guarded action")
	}
	if n := lineageErrors.Load(); n != 0 {
		t.Logf("%d capture deliveries were refused a lineage row (expected only for revoked or interrupted sessions)", n)
	}
	t.Logf("runner PID %d -> SIGKILL -> PID %d; a1=%s a2=%s a3=%s b1=%s; exchanges a1=%s a2=%s; held/interrupted c1=%s d1=%s captured nothing",
		firstPID, secondPID, a1.receipt.ID, a2.receipt.ID, a3.receipt.ID, b1.receipt.ID, capA1[0].id, capA2[0].id, c1.receipt.ID, d1.receipt.ID)
}
