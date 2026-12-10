package sandbox

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// This launches the actual cmd/artex-runner binary against rootless Podman.
// It supplements, but cannot substitute for, the six panel/model checkpoints.
func TestExecutionRunnerProcessRecoveryPodman(t *testing.T) {
	binary := os.Getenv("ARTEX_PHASE17_RUNNER_BINARY")
	if binary == "" || os.Getenv("ARTEX_SANDBOX_DOCKER_TEST") != "1" {
		t.Skip("requires built runner, rootless Podman and isolated target IP")
	}
	ip := os.Getenv("ARTEX_SANDBOX_TEST_TARGET_IP")
	if parsed := net.ParseIP(ip); parsed == nil || parsed.IsLoopback() {
		t.Fatal("isolated target address required")
	}
	for _, checkpoint := range []string{"reserved", "side_effect_before_ack", "completed"} {
		t.Run(checkpoint, func(t *testing.T) {
			root := t.TempDir()
			for _, dir := range []string{root, filepath.Join(root, "tasks"), filepath.Join(root, "egress-audit")} {
				if err := os.MkdirAll(dir, 0777); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(dir, 0777); err != nil {
					t.Fatal(err)
				}
			}
			var operations atomic.Int32
			reached := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			unblock := func() { once.Do(func() { close(release) }) }
			defer unblock()
			ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
			if err != nil {
				t.Fatal(err)
			}
			target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if operations.Add(1) == 1 {
					close(reached)
				}
				if checkpoint == "side_effect_before_ack" {
					select {
					case <-release:
					case <-r.Context().Done():
						return
					}
				}
				fmt.Fprint(w, "PHASE17_RUNNER_PROCESS_PROOF")
			}))
			target.Listener = ln
			target.Start()
			defer target.Close()
			defer unblock()
			port, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			addr := port.Addr().String()
			port.Close()
			taskID := "p17-exec-" + strconv.FormatInt(time.Now().UnixNano(), 10)
			token := "phase17-synthetic-runner"
			client := NewClient("http://"+addr, token)
			var running *exec.Cmd
			start := func() int {
				t.Helper()
				cmd := exec.Command(binary)
				cmd.Env = append(os.Environ(), "ARTEX_RUNNER_ADDR="+addr, "ARTEX_RUNNER_TOKEN="+token, "ARTEX_RUNNER_BACKEND=docker", "DOCKER_HOST=unix://"+os.Getenv("ARTEX_SANDBOX_TEST_SOCKET"), "ARTEX_WORKER_IMAGE="+DefaultWorkerImage, "ARTEX_EGRESS_PROXY_IMAGE="+executionCaptureProxyImage, "ARTEX_WORKSPACE_ROOT="+filepath.Join(root, "tasks"), "ARTEX_HOST_WORKSPACE_ROOT="+filepath.Join(root, "tasks"), "ARTEX_AUDIT_ROOT="+filepath.Join(root, "egress-audit"), "ARTEX_HOST_AUDIT_ROOT="+filepath.Join(root, "egress-audit"), "ARTEX_RUNNER_EXECUTION_DB="+filepath.Join(root, "ledger", "executions.sqlite"), "ARTEX_TASK_NET_PREFIX=artex-p17-receipt-", "ARTEX_EGRESS_NET=artex-p17-receipt-egress")
				log, err := os.CreateTemp(root, "runner-*.log")
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { log.Close() })
				cmd.Stdout = log
				cmd.Stderr = log
				if err := cmd.Start(); err != nil {
					t.Fatal(err)
				}
				running = cmd
				deadline := time.Now().Add(15 * time.Second)
				for time.Now().Before(deadline) {
					ctx, cancel := context.WithTimeout(t.Context(), time.Second)
					health, err := client.Health(ctx)
					cancel()
					if err == nil && health.OK {
						return cmd.Process.Pid
					}
					time.Sleep(50 * time.Millisecond)
				}
				raw, _ := os.ReadFile(log.Name())
				t.Fatalf("runner did not become ready: %s", raw)
				return 0
			}
			kill := func() {
				t.Helper()
				if err := running.Process.Kill(); err != nil {
					t.Fatal(err)
				}
				err := running.Wait()
				if err == nil {
					t.Fatal("runner exited without SIGKILL")
				}
				ws, ok := running.ProcessState.Sys().(syscall.WaitStatus)
				if !ok || !ws.Signaled() || ws.Signal() != syscall.SIGKILL {
					t.Fatalf("unexpected exit: %v", err)
				}
				running = nil
			}
			defer func() {
				if running != nil {
					ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
					defer cancel()
					_, _ = client.Delete(ctx, taskID)
					_ = running.Process.Kill()
					_ = running.Wait()
				}
			}()
			firstPID := start()
			req := ExecRequest{Argv: []string{"curl", "-fsS", "--max-time", "30", target.URL + "/proof"}, TimeoutMS: 40000, Workdir: "/workspace", ScopeCIDRs: []string{ip + "/32"}}
			receipt, err := client.ReserveExecution(t.Context(), taskID, "intent-1", req)
			if err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			if checkpoint != "reserved" {
				go func() { _, err := client.StartExecution(t.Context(), taskID, receipt.ID, req); done <- err }()
				select {
				case <-reached:
				case err := <-done:
					t.Fatalf("execution ended before target: %v", err)
				case <-time.After(25 * time.Second):
					t.Fatal("target not reached")
				}
				if checkpoint == "completed" {
					select {
					case err := <-done:
						if err != nil {
							t.Fatal(err)
						}
					case <-time.After(10 * time.Second):
						t.Fatal("no acknowledgement")
					}
				}
			}
			kill()
			secondPID := start()
			if firstPID == secondPID {
				t.Fatal("PID did not change")
			}
			recovered, err := client.Execution(t.Context(), taskID, receipt.ID)
			if err != nil {
				t.Fatal(err)
			}
			expected := map[string]string{"reserved": "reserved", "side_effect_before_ack": "started", "completed": "completed"}[checkpoint]
			if recovered.State != expected {
				t.Fatalf("state=%s want %s", recovered.State, expected)
			}
			if checkpoint == "reserved" {
				if _, err := client.CancelExecution(t.Context(), taskID, receipt.ID); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := client.StartExecution(t.Context(), taskID, receipt.ID, req); err == nil {
				t.Fatal("replay accepted")
			}
			unblock()
			if checkpoint == "side_effect_before_ack" {
				select {
				case <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("old client did not terminate")
				}
			}
			want := int32(1)
			if checkpoint == "reserved" {
				want = 0
			}
			if operations.Load() != want {
				t.Fatalf("counter=%d want %d", operations.Load(), want)
			}
			t.Logf("runner PID %d -> SIGKILL -> PID %d; execution=%s recovered=%s target_operations=%d; replay refused", firstPID, secondPID, receipt.ID, recovered.State, operations.Load())
		})
	}
}
