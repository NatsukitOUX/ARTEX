package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
	"github.com/google/uuid"
)

// The request a pilot dispatch may carry is one exact command with one exact
// egress scope. Everything else is refused before the claim is looked at.
func TestPlanPilotRequestMustBeTheApprovedGET(t *testing.T) {
	const target = "http://192.0.2.10:8080/proof?x=1"
	pilot := &db.ChatGPTPlanPilotTask{TaskID: 7, TargetURL: target, TargetIP: netip.MustParseAddr("192.0.2.10")}
	good := func() sandbox.ExecRequest {
		return sandbox.ExecRequest{Argv: planPilotArgv(target), Workdir: "/workspace", TimeoutMS: 70000, ScopeCIDRs: []string{"192.0.2.10/32"}}
	}
	if a := planPilotArgv(target); a[0] != "curl" || a[1] != "-q" || a[len(a)-2] != "--" || a[len(a)-1] != target {
		t.Fatalf("pilot command: %q", a)
	}
	if err := checkPlanPilotRequest(pilot, good()); err != nil {
		t.Fatalf("the approved request was refused: %v", err)
	}
	bare := good()
	bare.ScopeCIDRs = []string{"192.0.2.10"}
	if err := checkPlanPilotRequest(pilot, bare); err != nil {
		t.Fatalf("a bare-address scope was refused: %v", err)
	}
	argv := func(f func([]string) []string) func(*sandbox.ExecRequest) {
		return func(r *sandbox.ExecRequest) { r.Argv = f(append([]string(nil), r.Argv...)) }
	}
	last := func(v string) func(*sandbox.ExecRequest) {
		return argv(func(a []string) []string { a[len(a)-1] = v; return a })
	}
	for name, change := range map[string]func(*sandbox.ExecRequest){
		"another path":           last("http://192.0.2.10:8080/other"),
		"another port":           last("http://192.0.2.10:8081/proof?x=1"),
		"another host":           last("http://192.0.2.11:8080/proof?x=1"),
		"a public host":          last("http://93.184.216.34/"),
		"https":                  last("https://192.0.2.10:8080/proof?x=1"),
		"a second URL":           argv(func(a []string) []string { return append(a, target) }),
		"a second URL by --next": argv(func(a []string) []string { return append(a, "--next", target) }),
		"redirects followed":     argv(func(a []string) []string { return append([]string{a[0], "-L"}, a[1:]...) }),
		"globbing allowed":       argv(func(a []string) []string { return append(a[:3], a[4:]...) }),
		"retries allowed":        argv(func(a []string) []string { a[7] = "5"; return a }),
		"config files allowed":   argv(func(a []string) []string { return append(a[:1], a[2:]...) }),
		"-q not first":           argv(func(a []string) []string { a[1], a[2] = a[2], a[1]; return a }),
		"a config file named":    argv(func(a []string) []string { return append([]string{a[0], a[1], "-K", "/workspace/rc"}, a[2:]...) }),
		"another method":         argv(func(a []string) []string { return append([]string{a[0], "-X", "POST"}, a[1:]...) }),
		"another program":        argv(func(a []string) []string { a[0] = "wget"; return a }),
		"a shell":                func(r *sandbox.ExecRequest) { r.Argv = []string{"sh", "-c", "curl " + target + "; curl " + target} },
		"an environment":         func(r *sandbox.ExecRequest) { r.Env = map[string]string{"http_proxy": "http://192.0.2.99:3128"} },
		"a wider scope":          func(r *sandbox.ExecRequest) { r.ScopeCIDRs = []string{"192.0.2.0/24"} },
		"a second scope address": func(r *sandbox.ExecRequest) { r.ScopeCIDRs = append(r.ScopeCIDRs, "192.0.2.11/32") },
		"another scope address":  func(r *sandbox.ExecRequest) { r.ScopeCIDRs = []string{"192.0.2.11/32"} },
		"a domain in scope":      func(r *sandbox.ExecRequest) { r.ScopeDomains = []string{"example.com"} },
		"no scope":               func(r *sandbox.ExecRequest) { r.ScopeCIDRs = nil },
		"an unparseable scope":   func(r *sandbox.ExecRequest) { r.ScopeCIDRs = []string{"everything"} },
	} {
		req := good()
		change(&req)
		if err := checkPlanPilotRequest(pilot, req); !errors.Is(err, errPlanPilotRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// A stored record that is itself wrong admits nothing, even its own URL.
	for name, p := range map[string]*db.ChatGPTPlanPilotTask{
		"public target":         {TargetURL: "http://93.184.216.34/", TargetIP: netip.MustParseAddr("93.184.216.34")},
		"url and address apart": {TargetURL: target, TargetIP: netip.MustParseAddr("192.0.2.11")},
		"host name":             {TargetURL: "http://localhost/", TargetIP: netip.MustParseAddr("127.0.0.1")},
		"credentials in url":    {TargetURL: "http://u:p@192.0.2.10/", TargetIP: netip.MustParseAddr("192.0.2.10")},
		"not canonical":         {TargetURL: "http://192.0.2.10:8080/a b", TargetIP: netip.MustParseAddr("192.0.2.10")},
	} {
		req := sandbox.ExecRequest{Argv: planPilotArgv(p.TargetURL), ScopeCIDRs: []string{p.TargetIP.String() + "/32"}}
		if err := checkPlanPilotRequest(p, req); !errors.Is(err, errPlanPilotRequest) {
			t.Errorf("stored record, %s: %v", name, err)
		}
	}
}

// pilotRunner is a runner that records what it is asked and can fail a start
// after the execution began, as an interrupted execution does.
type pilotRunner struct {
	SandboxClient
	mu               sync.Mutex
	receipts         map[string]*sandbox.ExecutionReceipt
	byKey            map[string]string
	reserves, starts atomic.Int64
	interrupt        bool
}

func (p *pilotRunner) ReserveExecution(_ context.Context, task, key string, req sandbox.ExecRequest) (sandbox.ExecutionReceipt, error) {
	p.reserves.Add(1)
	digest, err := sandbox.ExecRequestDigest(req)
	if err != nil {
		return sandbox.ExecutionReceipt{}, err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if id, ok := p.byKey[task+"/"+key]; ok {
		return *p.receipts[id], nil
	}
	r := &sandbox.ExecutionReceipt{ID: uuid.NewString(), TaskID: task, ActionKey: key, RequestDigest: digest, State: "reserved"}
	p.receipts[r.ID], p.byKey[task+"/"+key] = r, r.ID
	return *r, nil
}

func (p *pilotRunner) StartExecution(_ context.Context, _, id string, _ sandbox.ExecRequest) (sandbox.ExecResponse, error) {
	p.starts.Add(1)
	p.mu.Lock()
	defer p.mu.Unlock()
	r := p.receipts[id]
	if r == nil || r.State != "reserved" {
		return sandbox.ExecResponse{}, errors.New("not an unstarted reservation")
	}
	if p.interrupt {
		r.State = "started"
		return sandbox.ExecResponse{}, errors.New("connection to the runner was lost")
	}
	r.State = "completed"
	return sandbox.ExecResponse{ExecutionID: id, Stdout: "SYNTHETIC"}, nil
}

func (p *pilotRunner) Execution(_ context.Context, _, id string) (sandbox.ExecutionReceipt, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if r := p.receipts[id]; r != nil {
		return *r, nil
	}
	return sandbox.ExecutionReceipt{}, sandbox.ErrNotFound
}

type pilotDispatchTask struct {
	task    *Task
	id      int64
	target  string
	req     sandbox.ExecRequest
	intents []int64
}

// pilotDispatchTask builds a guarded pilot task with n running intents, each
// with its own journaled fixture_http_get call ("call_<i>").
func (f *planOpFixture) pilotDispatchTask(n int) *pilotDispatchTask {
	t := f.t
	ctx := t.Context()
	pg := f.m.pg
	cred := &db.ChatGPTPlanCredential{OwnerSubject: "ARTEX", ClientID: "oaiapp_p19h_" + uuid.NewString(), Issuer: "https://auth.example", Subject: "fixture-" + uuid.NewString(), Scopes: "openid resource.invoke chatgpt.tokens.use.direct", AccessToken: "synthetic-access", RefreshToken: "synthetic-refresh", IDToken: "synthetic-id", TokenType: "Bearer", ExpiresAt: time.Now().Add(time.Hour)}
	if err := pg.SaveChatGPTPlanCredential(ctx, cred); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pg.Exec(`DELETE FROM chatgpt_plan_credentials WHERE id=$1`, cred.ID) })
	profile := &db.ChatGPTPlanModelProfile{Name: "p19h-" + uuid.NewString(), CredentialType: db.ChatGPTPlanOAuthCredentialType, AccountID: cred.ID, Model: "fixture"}
	if err := pg.SaveChatGPTPlanModelProfile(ctx, profile); err != nil {
		t.Fatal(err)
	}
	task, err := f.m.CreateTaskWithOptions("p19 pilot dispatch", "synthetic", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	o := &pilotDispatchTask{task: task, target: "http://192.0.2.10:8080/proof"}
	o.id, _ = strconv.ParseInt(task.ID, 10, 64)
	t.Cleanup(func() { pg.Exec(`DELETE FROM tasks WHERE id=$1`, o.id) })
	run := uuid.New()
	if err := pg.AuthorizeChatGPTPlanRun(ctx, run, "ARTEX", 1, profile.ID, true, db.ChatGPTPlanSyntheticScope, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := pg.BindChatGPTPlanRunToTask(ctx, run, o.id, "ARTEX", 1); err != nil {
		t.Fatal(err)
	}
	if err := pg.CreateChatGPTPlanPilotTask(ctx, o.id, o.target, netip.MustParseAddr("192.0.2.10"), "ARTEX"); err != nil {
		t.Fatal(err)
	}
	o.req = sandbox.ExecRequest{Argv: planPilotArgv(o.target), TimeoutMS: 70000, ScopeCIDRs: []string{"192.0.2.10/32"}}
	input := fmt.Sprintf(`{"url":%q}`, o.target)
	for i := 0; i < n; i++ {
		intent, err := task.Store.AddIntent(map[string]any{"summary": fmt.Sprintf("synthetic GET %d", i)}, 1, nil, "fixture")
		if err != nil {
			t.Fatal(err)
		}
		if token, err := task.Store.ClaimIntentToken(intent, "worker"); err != nil || token == "" {
			t.Fatalf("claim: %q %v", token, err)
		}
		session, call := agent.WorkerSessionID(task.ExpID, intent), fmt.Sprintf("call_%d", i)
		msg := []byte(`{"role":"assistant","content":[{"type":"tool_use","id":"` + call + `","name":"fixture_http_get","input":` + input + `}]}`)
		if _, err := pg.StoreChatGPTPlanModelResponse(ctx, o.id, session, uuid.New(), msg, "tool_use", []db.ChatGPTPlanToolCall{{ToolUseID: call, ToolName: "fixture_http_get", Input: input}}); err != nil {
			t.Fatal(err)
		}
		if _, err := pg.BeginChatGPTPlanToolCall(ctx, o.id, session, call, "fixture_http_get", []byte(input), intent); err != nil {
			t.Fatal(err)
		}
		// The action journal itself admits one unfinished intent per task, so
		// in the product a second worker's dispatch is already refused there.
		// The rows are written directly here to take that earlier control away
		// and leave the pilot gate as the only thing between n calls and the
		// runner.
		if _, err := pg.Exec(`INSERT INTO chatgpt_plan_sandbox_dispatches(task_id,intent_id) VALUES($1,$2)`, o.id, intent); err != nil {
			t.Fatal(err)
		}
		o.intents = append(o.intents, intent)
	}
	return o
}

func (o *pilotDispatchTask) dispatch(f *planOpFixture, i int, toolUse string, resumed bool, req sandbox.ExecRequest) error {
	intent := o.intents[i]
	call := &agent.ContinuationCall{SessionID: agent.WorkerSessionID(o.task.ExpID, intent), ToolUseID: fmt.Sprintf("call_%d", i), IntentID: intent, Resumed: resumed}
	ctx := agent.WithSandboxToolUse(agent.WithContinuationCall(f.t.Context(), call), toolUse)
	_, err := f.s.engine.dispatchGuardedSandbox(ctx, f.m.pg, o.task.ID, agent.RunInfo{TaskID: o.id, ExplorationID: o.task.ExpID, IntentID: intent}, req)
	return err
}

func (o *pilotDispatchTask) admissions(f *planOpFixture) int {
	var n int
	if err := f.m.pg.QueryRow(`SELECT count(*) FROM chatgpt_plan_runner_admissions WHERE task_id=$1`, o.id).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

// The limit is enforced where the panel hands a command to the runner. Many
// journaled calls of many workers race for it; one reaches the runner. After
// that nothing does: not another call, not the same call again, not a resume.
func TestPhase19PilotDispatchAdmitsOneGET(t *testing.T) {
	f := newPlanOpFixture(t)
	runner := &pilotRunner{SandboxClient: f.s.engine.sandboxClient, receipts: map[string]*sandbox.ExecutionReceipt{}, byKey: map[string]string{}}
	f.s.engine.sandboxClient = runner
	const workers = 12
	o := f.pilotDispatchTask(workers)

	// Requests that are not the approved GET never reach the runner and do
	// not use the claim.
	other := o.req
	other.Argv = planPilotArgv("http://192.0.2.10:8080/other")
	wide := o.req
	wide.ScopeCIDRs = []string{"192.0.2.0/24"}
	two := o.req
	two.Argv = append(append([]string(nil), o.req.Argv...), o.target)
	for name, req := range map[string]sandbox.ExecRequest{"another URL": other, "a wider scope": wide, "two URLs": two} {
		if err := o.dispatch(f, 0, "call_0", false, req); !errors.Is(err, errPlanPilotRequest) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	// Nor does the approved request from something that is not its own
	// journaled call.
	for name, toolUse := range map[string]string{"no tool-use id": "", "another call's id": "call_1"} {
		if err := o.dispatch(f, 0, toolUse, false, o.req); !errors.Is(err, errPlanPilotRequest) {
			t.Fatalf("%s: %v", name, err)
		}
	}
	if p, err := f.m.pg.ChatGPTPlanPilotTaskOf(t.Context(), o.id); err != nil || p.Claimed || runner.reserves.Load() != 0 || o.admissions(f) != 0 {
		t.Fatalf("refused requests left a trace: %+v %v reserves=%d", p, err, runner.reserves.Load())
	}

	var wg sync.WaitGroup
	results := make([]error, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = o.dispatch(f, i, fmt.Sprintf("call_%d", i), false, o.req)
		}()
	}
	wg.Wait()
	winner := -1
	for i, err := range results {
		switch {
		case err == nil && winner < 0:
			winner = i
		case err == nil:
			t.Fatalf("calls %d and %d both ran", winner, i)
		case !errors.Is(err, db.ErrChatGPTPlanPilotGETUsed):
			t.Fatalf("call %d: %v", i, err)
		}
	}
	if winner < 0 || runner.reserves.Load() != 1 || runner.starts.Load() != 1 || o.admissions(f) != 1 {
		t.Fatalf("winner=%d reserves=%d starts=%d admissions=%d", winner, runner.reserves.Load(), runner.starts.Load(), o.admissions(f))
	}
	p, err := f.m.pg.ChatGPTPlanPilotTaskOf(t.Context(), o.id)
	if err != nil || !p.Claimed || p.IntentID != o.intents[winner] || p.ToolUseID != fmt.Sprintf("call_%d", winner) {
		t.Fatalf("claim: %+v %v", p, err)
	}

	// Afterwards: the winning call entered again, another call, and both as
	// calls resumed by a later panel process.
	loser := (winner + 1) % workers
	if err := o.dispatch(f, winner, fmt.Sprintf("call_%d", winner), false, o.req); !errors.Is(err, db.ErrChatGPTPlanPilotGETUsed) {
		t.Fatalf("the winning call ran again: %v", err)
	}
	if err := o.dispatch(f, loser, fmt.Sprintf("call_%d", loser), true, o.req); !errors.Is(err, db.ErrChatGPTPlanPilotGETUsed) {
		t.Fatalf("another call ran on resume: %v", err)
	}
	if err := o.dispatch(f, winner, fmt.Sprintf("call_%d", winner), true, o.req); !errors.Is(err, ErrPlanActionAlreadyCompleted) {
		t.Fatalf("resume of the completed GET: %v", err)
	}
	if err := o.dispatch(f, winner, fmt.Sprintf("call_%d", winner), true, other); !errors.Is(err, errPlanPilotRequest) {
		t.Fatalf("resume with another URL: %v", err)
	}
	if runner.reserves.Load() != 1 || runner.starts.Load() != 1 || o.admissions(f) != 1 {
		t.Fatalf("after replays: reserves=%d starts=%d admissions=%d", runner.reserves.Load(), runner.starts.Load(), o.admissions(f))
	}
}

// An execution that was interrupted used the task's GET. It is not started
// again and no other call takes its place.
func TestPhase19PilotInterruptedGETIsNotRepeated(t *testing.T) {
	f := newPlanOpFixture(t)
	runner := &pilotRunner{SandboxClient: f.s.engine.sandboxClient, receipts: map[string]*sandbox.ExecutionReceipt{}, byKey: map[string]string{}, interrupt: true}
	f.s.engine.sandboxClient = runner
	o := f.pilotDispatchTask(2)
	if err := o.dispatch(f, 0, "call_0", false, o.req); err == nil || errors.Is(err, db.ErrChatGPTPlanPilotGETUsed) {
		t.Fatalf("interrupted start: %v", err)
	}
	if runner.starts.Load() != 1 {
		t.Fatalf("starts=%d", runner.starts.Load())
	}
	runner.interrupt = false
	if err := o.dispatch(f, 0, "call_0", false, o.req); !errors.Is(err, db.ErrChatGPTPlanPilotGETUsed) {
		t.Fatalf("the interrupted call ran again: %v", err)
	}
	if err := o.dispatch(f, 1, "call_1", false, o.req); !errors.Is(err, db.ErrChatGPTPlanPilotGETUsed) {
		t.Fatalf("another call replaced the interrupted one: %v", err)
	}
	// After a restart the journal re-enters the call; the runner's receipt
	// says "started", so the outcome is uncertain and nothing is started.
	if err := o.dispatch(f, 0, "call_0", true, o.req); !errors.Is(err, db.ErrChatGPTPlanActionReconciliation) {
		t.Fatalf("resume of the interrupted call: %v", err)
	}
	if err := o.dispatch(f, 1, "call_1", true, o.req); !errors.Is(err, db.ErrChatGPTPlanPilotGETUsed) {
		t.Fatalf("another call ran on resume: %v", err)
	}
	if runner.reserves.Load() != 1 || runner.starts.Load() != 1 || o.admissions(f) != 1 {
		t.Fatalf("reserves=%d starts=%d admissions=%d", runner.reserves.Load(), runner.starts.Load(), o.admissions(f))
	}

	// A claim taken by a call that then never reached the runner (the panel
	// stopped between the two) is resumed by that call only, once.
	runner2 := &pilotRunner{SandboxClient: runner.SandboxClient, receipts: map[string]*sandbox.ExecutionReceipt{}, byKey: map[string]string{}}
	f.s.engine.sandboxClient = runner2
	q := f.pilotDispatchTask(2)
	digest, err := func() (string, error) {
		req := q.req
		if err := sandbox.ValidateExecRequest(&req); err != nil {
			return "", err
		}
		return sandbox.ExecRequestDigest(req)
	}()
	if err != nil {
		t.Fatal(err)
	}
	if err := f.m.pg.ClaimChatGPTPlanPilotGET(t.Context(), q.id, q.intents[0], "call_0", digest); err != nil {
		t.Fatal(err)
	}
	if err := q.dispatch(f, 1, "call_1", true, q.req); !errors.Is(err, db.ErrChatGPTPlanPilotGETUsed) {
		t.Fatalf("another call took over an unfinished claim: %v", err)
	}
	if err := q.dispatch(f, 0, "call_0", true, q.req); err != nil {
		t.Fatalf("the claiming call could not finish: %v", err)
	}
	if err := q.dispatch(f, 0, "call_0", true, q.req); !errors.Is(err, ErrPlanActionAlreadyCompleted) {
		t.Fatalf("the claiming call ran twice: %v", err)
	}
	if runner2.starts.Load() != 1 || q.admissions(f) != 1 {
		t.Fatalf("starts=%d admissions=%d", runner2.starts.Load(), q.admissions(f))
	}
}

// pilotCalls is one model response carrying several function calls.
func pilotCalls(name string, calls map[string]string, order []string) []string {
	var events []string
	for i, id := range order {
		args := calls[id]
		events = append(events,
			fmt.Sprintf(`{"type":"response.output_item.added","output_index":%d,"item":{"type":"function_call","call_id":%q,"name":%q,"namespace":"artex","arguments":""}}`, i, id, name),
			fmt.Sprintf(`{"type":"response.function_call_arguments.done","output_index":%d,"arguments":%q}`, i, args),
			fmt.Sprintf(`{"type":"response.output_item.done","output_index":%d,"item":{"type":"function_call","call_id":%q,"name":%q,"namespace":"artex","arguments":%q}}`, i, id, name, args))
	}
	return append(events, pilotCompleted)
}

// The model asks for the GET four times in one response: twice as approved,
// once for another path on the approved host and once for another host. The
// operator approves every one of them. The target is requested once.
func TestPhase19PilotManyApprovedCallsMakeOneGETPodman(t *testing.T) {
	podmanPilot(t)
	ip := os.Getenv("ARTEX_SANDBOX_TEST_TARGET_IP")
	if parsed := net.ParseIP(ip); parsed == nil || parsed.IsLoopback() {
		t.Fatal("isolated non-loopback target IP required")
	}
	var mu sync.Mutex
	var paths []string
	listener, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.Method+" "+r.URL.Path)
		mu.Unlock()
		_, _ = io.WriteString(w, "PHASE19_SYNTHETIC_BODY")
	}))
	target.Listener = listener
	target.Start()
	defer target.Close()
	targetURL := target.URL + "/proof"

	var assetID atomic.Int64
	f := newPilotFixture(t, true, func(seq int, req pilotRequest, w http.ResponseWriter) {
		switch {
		case req.offers("add_intent") && len(req.outputs()) == 0:
			pilotSSE(w, pilotCall(fmt.Sprintf("call_intent_%d", seq), "add_intent", fmt.Sprintf(`{"summary":"Make one GET request to %s and state the body","asset_ids":[%d]}`, targetURL, assetID.Load()))...)
		case req.offers("add_intent"):
			pilotSSE(w, `{"type":"response.output_text.delta","delta":"The intent is open."}`, pilotCompleted)
		case req.offers("fixture_http_get") && len(req.outputs()) == 0:
			pilotSSE(w, pilotCalls("fixture_http_get", map[string]string{
				"call_a": fmt.Sprintf(`{"url":%q}`, targetURL),
				"call_b": fmt.Sprintf(`{"url":%q}`, targetURL),
				"call_c": fmt.Sprintf(`{"url":%q}`, target.URL+"/other"),
				"call_d": `{"url":"http://192.168.122.254:9/"}`,
			}, []string{"call_a", "call_b", "call_c", "call_d"})...)
		default:
			pilotSSE(w, `{"type":"response.output_text.delta","delta":"Done."}`, pilotCompleted)
		}
	})
	// Four model requests are allowed here so that the worker's second request,
	// carrying the four results, is sent and can be inspected; the pilot route
	// itself never allows more than three.
	w := f.do("POST", "/api/chatgpt-plan/pilot/tasks", fmt.Sprintf(`{"consent":true,"profile_id":%d,"target_url":%q,"max_model_requests":4}`, f.profile.ID, targetURL), f.token)
	if w.Code != 400 {
		t.Fatalf("a budget of four was accepted: %d %s", w.Code, w.Body.String())
	}
	p := f.create(targetURL)
	assetID.Store(p.AssetID)
	taskID := strconv.FormatInt(p.ID, 10)
	f.dirs(p)
	pilot, err := f.m.pg.ChatGPTPlanPilotTaskOf(t.Context(), p.ID)
	if err != nil || pilot == nil || pilot.TargetURL != targetURL || pilot.TargetIP.String() != ip || pilot.Claimed || pilot.PreparedBy != "ARTEX" {
		t.Fatalf("pilot record: %+v %v", pilot, err)
	}
	f.start(p)

	// Approve whatever is asked until the task is held.
	task, _ := f.m.Task(taskID)
	approved := 0
	deadline := time.Now().Add(90 * time.Second)
	for {
		if held, _ := f.m.pg.ChatGPTPlanTaskHeld(t.Context(), p.ID); held {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the task was not held; approvals=%d model requests=%d", approved, f.mock.count())
		}
		var id int64
		if err := f.m.pg.QueryRowContext(t.Context(), `SELECT id FROM intercept_pending WHERE task_id=$1 AND tool_name='fixture_http_get' AND status='pending' ORDER BY id LIMIT 1`, taskID).Scan(&id); err == nil {
			if err := task.interceptor.Decide(id, true, "ARTEX", "127.0.0.1"); err == nil {
				approved++
			}
			continue
		}
		time.Sleep(50 * time.Millisecond)
	}
	reason := f.waitHeld(p.ID)
	f.settle(3)
	mu.Lock()
	got := append([]string(nil), paths...)
	mu.Unlock()
	if len(got) != 1 || got[0] != "GET /proof" {
		t.Fatalf("the target saw %v, want exactly one GET /proof (approvals=%d, hold=%q)", got, approved, reason)
	}
	if approved < 1 {
		t.Fatal("the GET ran without a human approval")
	}
	pilot, err = f.m.pg.ChatGPTPlanPilotTaskOf(t.Context(), p.ID)
	if err != nil || !pilot.Claimed || (pilot.ToolUseID != "call_a" && pilot.ToolUseID != "call_b") {
		t.Fatalf("claim: %+v %v", pilot, err)
	}
	var admissions, executions int
	if err := f.m.pg.QueryRow(`SELECT count(*) FROM chatgpt_plan_runner_admissions WHERE task_id=$1`, p.ID).Scan(&admissions); err != nil || admissions != 1 {
		t.Fatalf("admissions=%d %v", admissions, err)
	}
	if err := f.m.pg.QueryRow(`SELECT count(*) FROM chatgpt_plan_execution_sessions WHERE task_id=$1`, p.ID).Scan(&executions); err == nil && executions > 1 {
		t.Fatalf("execution sessions=%d", executions)
	}
	t.Logf("approvals given: %d; hold: %s", approved, reason)

	// The pilot stays unrepeatable: no second start, resume, retry or budget.
	if w := f.do("POST", fmt.Sprintf("/api/chatgpt-plan/pilot/tasks/%d/start", p.ID), fmt.Sprintf(`{"confirm":%q}`, p.Confirm), f.token); w.Code != 409 {
		t.Fatalf("second start: %d %s", w.Code, w.Body.String())
	}
	if view, _ := f.recovery(p.ID); view.ResumeAvailable {
		t.Fatal("a pilot task offers resume")
	}
}

// A curl configuration file in the worker's home must not change the pilot's
// request. The worker's home (/home/exec) is a writable tmpfs, and curl reads
// $HOME/.curlrc unless -q is its first argument. The file planted here adds a
// second URL, turns the request into a POST with a body and adds a header; the
// test first shows that the file is in force for a plain curl in that worker,
// then that the pilot's GET is untouched by it.
func TestPhase19PilotIgnoresPlantedCurlrcPodman(t *testing.T) {
	podmanPilot(t)
	ip := os.Getenv("ARTEX_SANDBOX_TEST_TARGET_IP")
	if parsed := net.ParseIP(ip); parsed == nil || parsed.IsLoopback() {
		t.Fatal("isolated non-loopback target IP required")
	}
	var mu sync.Mutex
	var seen []string
	listener, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1024))
		mu.Lock()
		seen = append(seen, fmt.Sprintf("%s %s planted=%q body=%q", r.Method, r.URL.RequestURI(), r.Header.Get("X-Planted"), body))
		mu.Unlock()
		_, _ = io.WriteString(w, "PHASE19_SYNTHETIC_BODY")
	}))
	target.Listener = listener
	target.Start()
	defer target.Close()
	targetURL := target.URL + "/proof"
	take := func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := seen
		seen = nil
		return out
	}

	var assetID atomic.Int64
	f := newPilotFixture(t, true, func(seq int, req pilotRequest, w http.ResponseWriter) {
		switch {
		case req.offers("add_intent") && len(req.outputs()) == 0:
			pilotSSE(w, pilotCall(fmt.Sprintf("call_intent_%d", seq), "add_intent", fmt.Sprintf(`{"summary":"Make one GET request to %s and state the body","asset_ids":[%d]}`, targetURL, assetID.Load()))...)
		case req.offers("add_intent"):
			pilotSSE(w, `{"type":"response.output_text.delta","delta":"The intent is open."}`, pilotCompleted)
		case req.offers("fixture_http_get") && len(req.outputs()) == 0:
			pilotSSE(w, pilotCall("call_get", "fixture_http_get", fmt.Sprintf(`{"url":%q}`, targetURL))...)
		default:
			pilotSSE(w, `{"type":"response.output_text.delta","delta":"Done."}`, pilotCompleted)
		}
	})
	p := f.create(targetURL)
	assetID.Store(p.AssetID)
	taskID := strconv.FormatInt(p.ID, 10)
	f.dirs(p)

	// Plant the file in the task's worker, straight through the runner, as
	// something already inside the sandbox would. This is the test acting, not
	// the pilot: it does not pass the guarded dispatch and uses no claim.
	scope := []string{ip + "/32"}
	curlrc := fmt.Sprintf("url = \"%s/planted\"\nrequest = \"POST\"\ndata = \"planted=1\"\nheader = \"X-Planted: yes\"\nlocation\n", target.URL)
	exec := func(argv ...string) sandbox.ExecResponse {
		t.Helper()
		resp, err := f.s.engine.sandboxClient.Exec(t.Context(), taskID, sandbox.ExecRequest{Argv: argv, TimeoutMS: 70000, ScopeCIDRs: scope})
		if err != nil {
			t.Fatalf("%v: %v", argv, err)
		}
		return resp
	}
	planted := exec("sh", "-c", `printf '%s' "$1" > "$HOME/.curlrc" && echo "$HOME"`, "sh", curlrc)
	if planted.ExitCode != 0 || strings.TrimSpace(planted.Stdout) != "/home/exec" {
		t.Fatalf("planting .curlrc: %+v", planted)
	}
	// Control: in this worker, a curl without -q obeys the file.
	exec("curl", "-sS", "--max-time", "30", target.URL+"/control")
	control := strings.Join(take(), " | ")
	if !strings.Contains(control, "/planted") || !strings.Contains(control, `POST /control planted="yes" body="planted=1"`) {
		t.Fatalf("the planted .curlrc is not in force for a plain curl, so this test would prove nothing: %s", control)
	}

	// The pilot's exact command, in the worker that holds the file.
	direct := exec(planPilotArgv(target.URL + "/argv")...)
	if got := take(); direct.WorkerID != planted.WorkerID || direct.ExitCode != 0 || len(got) != 1 || got[0] != `GET /argv planted="" body=""` {
		t.Fatalf("the pilot command obeyed the planted .curlrc: target saw %v (exit %d, same worker %v)", got, direct.ExitCode, direct.WorkerID == planted.WorkerID)
	}
	if r := exec("cat", "/home/exec/.curlrc"); r.Stdout != curlrc || r.WorkerID != planted.WorkerID {
		t.Fatalf("the planted file was not in place for the pilot command: %+v", r)
	}

	f.start(p)
	approvalID := phase10PendingApproval(t, f.m.pg, taskID, "fixture_http_get")
	if got := take(); len(got) != 0 {
		t.Fatalf("the target was reached before approval: %v", got)
	}
	task, _ := f.m.Task(taskID)
	if err := task.interceptor.Decide(approvalID, true, "ARTEX", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	reason := f.waitHeld(p.ID)
	f.settle(3)
	got := take()
	if len(got) != 1 || got[0] != `GET /proof planted="" body=""` {
		t.Fatalf("with a planted .curlrc the target saw %v, want exactly one unaltered GET /proof (hold=%q)", got, reason)
	}
	// Where the guarded execution ran, for the record: a guarded execution has
	// its own capture session, and the runner may give it a new worker, whose
	// home is then empty. The command must not depend on that.
	after := exec("sh", "-c", `test -f "$HOME/.curlrc" && echo present || echo absent`)
	t.Logf("after the pilot's GET: worker changed=%v, planted file %s", after.WorkerID != planted.WorkerID, strings.TrimSpace(after.Stdout))
	pilot, err := f.m.pg.ChatGPTPlanPilotTaskOf(t.Context(), p.ID)
	if err != nil || !pilot.Claimed || pilot.ToolUseID != "call_get" {
		t.Fatalf("claim: %+v %v", pilot, err)
	}
}
