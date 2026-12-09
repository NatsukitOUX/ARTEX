package agent

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/sandbox"
	actool "github.com/Autumn-27/norma/tool"
)

type dispatchGuardRunner struct{ calls int }

func (r *dispatchGuardRunner) Exec(context.Context, string, sandbox.ExecRequest) (sandbox.ExecResponse, error) {
	r.calls++
	return sandbox.ExecResponse{ExitCode: 0}, nil
}

func TestGuardedWebFetchJournalFailureStopsHTTP(t *testing.T) {
	old := CurrentSandboxExecutor()
	SetSandboxExecutor(&SandboxExecutor{Mode: sandbox.ModeRequired})
	t.Cleanup(func() { SetSandboxExecutor(old) })
	operations := 0
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		operations++
		_, _ = w.Write([]byte("unexpected"))
	}))
	defer target.Close()
	ctx := WithRunInfo(context.Background(), RunInfo{TaskID: 7, ExplorationID: 8, IntentID: 9})
	ctx = WithSandboxRunInfo(ctx, SandboxRunInfo{TaskID: "7", ScopeCIDRs: []string{"127.0.0.1/32"}, BeforeExec: func(context.Context, RunInfo) error { return errors.New("journal failed") }})
	tool := NewWebFetchTool(ctx, "", "")
	input, _ := json.Marshal(map[string]string{"url": target.URL})
	result, err := tool.Call(ctx, input, &actool.ToolContext{})
	if err != nil || !result.IsError || !strings.Contains(result.Flatten(), "journal failed") || operations != 0 {
		t.Fatalf("unguarded WebFetch: result=%+v err=%v operations=%d", result, err, operations)
	}
}

func TestSandboxDispatchGuardRunsBeforeRunner(t *testing.T) {
	runner := &dispatchGuardRunner{}
	old := CurrentSandboxExecutor()
	SetSandboxExecutor(&SandboxExecutor{Mode: sandbox.ModeRequired, Runner: runner})
	t.Cleanup(func() { SetSandboxExecutor(old) })
	refused := errors.New("dispatch journal unavailable")
	ctx := WithRunInfo(context.Background(), RunInfo{TaskID: 7, ExplorationID: 8, IntentID: 9})
	ctx = WithSandboxRunInfo(ctx, SandboxRunInfo{TaskID: "7", BeforeExec: func(_ context.Context, run RunInfo) error {
		if run.TaskID != 7 || run.ExplorationID != 8 || run.IntentID != 9 {
			t.Fatalf("wrong run attribution: %+v", run)
		}
		return refused
	}})
	if _, err := ExecInSandbox(ctx, []string{"true"}, "", 1000, nil); !errors.Is(err, refused) {
		t.Fatalf("journal failure was not propagated: %v", err)
	}
	if runner.calls != 0 {
		t.Fatalf("runner received %d unjournaled calls", runner.calls)
	}
}
