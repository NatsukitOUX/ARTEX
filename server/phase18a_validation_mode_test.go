package server

import (
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sandbox"
)

func TestPlanValidationModeIsOffUnlessFullyAndSafelyConfigured(t *testing.T) {
	const mock = "http://127.0.0.1:4010/v1/responses"
	env := func(kv ...string) func(string) string {
		m := map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return func(k string) string { return m[k] }
	}
	if cfg, err := PlanValidationFromEnv(env(), sandbox.ModeRequired); cfg != nil || err != nil {
		t.Fatalf("default: %+v %v", cfg, err)
	}
	cfg, err := PlanValidationFromEnv(env("ARTEX_PLAN_VALIDATION", PlanValidationAck, "ARTEX_PLAN_VALIDATION_MOCK_URL", mock), sandbox.ModeRequired)
	if err != nil || cfg == nil || cfg.MockResponsesURL != mock || cfg.Faultpoint != "" || cfg.Observe {
		t.Fatalf("on: %+v %v", cfg, err)
	}
	cfg, err = PlanValidationFromEnv(env("ARTEX_PLAN_VALIDATION", PlanValidationAck, "ARTEX_PLAN_VALIDATION_MOCK_URL", mock, "ARTEX_PLAN_VALIDATION_FAULTPOINT", "observe"), sandbox.ModeRequired)
	if err != nil || cfg == nil || !cfg.Observe || cfg.Faultpoint != "" {
		t.Fatalf("observe: %+v %v", cfg, err)
	}
	// Anything half-configured, mistyped or pointing elsewhere stops the start.
	refused := map[string][]string{
		"mock url without the acknowledgement":   {"ARTEX_PLAN_VALIDATION_MOCK_URL", mock},
		"faultpoint without the acknowledgement": {"ARTEX_PLAN_VALIDATION_FAULTPOINT", "observe"},
		"another acknowledgement value":          {"ARTEX_PLAN_VALIDATION", "1", "ARTEX_PLAN_VALIDATION_MOCK_URL", mock},
		"acknowledgement without a mock url":     {"ARTEX_PLAN_VALIDATION", PlanValidationAck},
		"unknown faultpoint":                     {"ARTEX_PLAN_VALIDATION", PlanValidationAck, "ARTEX_PLAN_VALIDATION_MOCK_URL", mock, "ARTEX_PLAN_VALIDATION_FAULTPOINT", "no.such.point"},
	}
	for _, u := range []string{
		"https://127.0.0.1:4010/v1/responses", "http://localhost:4010/v1/responses", "http://127.0.0.2:4010/v1/responses",
		"http://[::1]:4010/v1/responses", "http://0.0.0.0:4010/v1/responses", "http://127.0.0.1/v1/responses",
		"http://127.0.0.1:4010/backend-api/codex/responses", "http://127.0.0.1:4010/v1/responses?x=1", "http://user@127.0.0.1:4010/v1/responses",
		"http://127.0.0.1.example.com:4010/v1/responses", "https://chatgpt.com/backend-api/codex/responses", "https://api.openai.com/v1/responses",
		"http://192.168.122.1:4010/v1/responses", "http://127.0.0.1:4010/v1/responses/", "http://127.0.0.1:4010/v1/responses#f",
	} {
		refused["mock url "+u] = []string{"ARTEX_PLAN_VALIDATION", PlanValidationAck, "ARTEX_PLAN_VALIDATION_MOCK_URL", u}
	}
	for name, kv := range refused {
		if cfg, err := PlanValidationFromEnv(env(kv...), sandbox.ModeRequired); err == nil || cfg != nil {
			t.Errorf("%s: accepted %+v", name, cfg)
		}
	}
	for _, mode := range []string{sandbox.ModeOff, "", "auto"} {
		if mode == sandbox.ModeRequired {
			continue
		}
		if cfg, err := PlanValidationFromEnv(env("ARTEX_PLAN_VALIDATION", PlanValidationAck, "ARTEX_PLAN_VALIDATION_MOCK_URL", mock), mode); err == nil || cfg != nil {
			t.Errorf("sandbox mode %q: accepted", mode)
		}
	}
}

func TestPlanValidationFixtureTargetIsALiteralHTTPAddress(t *testing.T) {
	for _, ok := range []string{"http://192.0.2.10/", "http://192.0.2.10:8080/a?b=c", "http://[2001:db8::1]:80/x", "http://192.168.122.1:8080/", "http://10.1.2.3/", "http://127.0.0.1:9/", "http://169.254.10.1/", "http://[fd00::1]/"} {
		if _, err := planValidationTarget(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{
		"http://8.8.8.8/", "http://1.1.1.1:80/x", "http://[2606:4700:4700::1111]/", "http://0.0.0.0/", "http://224.0.0.1/", "http://[::ffff:8.8.8.8]/", "http://172.32.0.1/", "http://192.169.0.1/",
		"", "https://192.0.2.10/", "http://example.com/", "http://localhost/", "http://user:pw@192.0.2.10/", "http://192.0.2.10/#f",
		"-o /tmp/x http://192.0.2.10/", "file:///etc/passwd", "gopher://192.0.2.10/", "http://192.0.2.10 -o /tmp/x", "http://" + strings.Repeat("1", 600),
	} {
		if got, err := planValidationTarget(bad); err == nil {
			t.Errorf("%q accepted as %q", bad, got)
		}
	}
}

// With the mode off, which is every ordinary start, the validation routes do
// not exist, and a guarded task still never falls back to the ordinary
// provider chain: it resolves to no agents at all.
func TestPlanValidationModeOffLeavesNoRouteAndNoFallback(t *testing.T) {
	f := newPlanOpFixture(t)
	if f.s.planValidation != nil {
		t.Fatal("validation mode is on by default")
	}
	for _, path := range []string{"/api/chatgpt-plan/validation/tasks", "/api/chatgpt-plan/validation/tasks/1/start"} {
		w := f.do("POST", path, `{"consent":true,"target_ip":"192.0.2.10"}`, f.token)
		if w.Code != 404 && w.Code != 405 {
			t.Fatalf("%s with the mode off: %d %s", path, w.Code, w.Body.String())
		}
	}
	before := 0
	if err := f.m.pg.QueryRow(`SELECT count(*) FROM chatgpt_plan_task_identity`).Scan(&before); err != nil {
		t.Fatal(err)
	}
	guarded := f.uncertain("ARTEX", "started")
	pl, wk, isGuarded := f.s.planAgentsFor(guarded.task)
	if !isGuarded || pl != nil || wk != nil {
		t.Fatalf("guarded task agents with the mode off: %v %v guarded=%v", pl, wk, isGuarded)
	}
	if f.s.engine.ReadyFor(guarded.task) {
		t.Fatal("a guarded task is runnable without its guarded provider")
	}
	plain, err := f.m.CreateTaskWithOptions("plain", "synthetic", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.m.pg.Exec(`DELETE FROM tasks WHERE id=$1`, plain.ID) })
	if _, _, isGuarded := f.s.planAgentsFor(plain); isGuarded {
		t.Fatal("an ordinary task is treated as guarded")
	}
	if f.s.planValidationActive() {
		t.Fatal("validation agents exist with the mode off")
	}
}
