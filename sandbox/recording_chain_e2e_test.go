package sandbox

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/traffic"
)

// TestPodmanRecordingChainProbe investigates whether a worker can send a
// synthetic request through the real recorder and still have the final dial
// checked by an EgressPolicy. It is an opt-in architecture probe, not the
// production task path: curl explicitly selects the recorder and the policy
// on the recorder's upstream connection is local to this test.
func TestPodmanRecordingChainProbe(t *testing.T) {
	if os.Getenv("ARTEX_SANDBOX_DOCKER_TEST") != "1" {
		t.Skip("requires disposable Podman worker images and socket")
	}
	ip := os.Getenv("ARTEX_SANDBOX_TEST_TARGET_IP")
	if parsed := net.ParseIP(ip); parsed == nil || parsed.IsLoopback() {
		t.Skip("set ARTEX_SANDBOX_TEST_TARGET_IP to a non-loopback local synthetic target address")
	}
	ctx := t.Context()
	var hits atomic.Int32
	var unrecordedHits atomic.Int32
	targetListener, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/phase13-normal-worker-path" {
			unrecordedHits.Add(1)
			_, _ = w.Write([]byte("PHASE13_NORMAL_PATH"))
			return
		}
		if r.URL.Path != "/phase12-condition" {
			http.NotFound(w, r)
			return
		}
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("PHASE12_SYNTHETIC_PROOF"))
	}))
	target.Listener = targetListener
	target.Start()
	defer target.Close()

	finalAudit := filepath.Join(t.TempDir(), "upstream.jsonl")
	policy, err := NewEgressPolicy("phase12-recorder-upstream", nil, []string{ip + "/32"}, NewEgressLogger("phase12-recorder-upstream", finalAudit, nil))
	if err != nil {
		t.Fatal(err)
	}
	finalProxy := httptest.NewServer(NewEgressProxy(policy))
	defer finalProxy.Close()

	probe, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	recorderAddr := probe.Addr().String()
	_ = probe.Close()
	recorder, err := traffic.Open(t.TempDir(), recorderAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer recorder.Close()
	if err := recorder.SetUpstreamProxy(finalProxy.URL); err != nil {
		t.Fatal(err)
	}
	go func() { _ = recorder.Start() }()
	for i := 0; i < 100; i++ {
		conn, err := net.DialTimeout("tcp", recorderAddr, 50*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	ws, audit := t.TempDir(), t.TempDir()
	_ = os.Chmod(ws, 0o755)
	_ = os.Chmod(audit, 0o755)
	socket := os.Getenv("ARTEX_SANDBOX_TEST_SOCKET")
	if socket == "" {
		socket = "/var/run/docker.sock"
	}
	backend := NewDockerBackend(DockerConfig{SocketPath: socket, WorkerImage: DefaultWorkerImage, ProxyImage: DefaultProxyImage, WorkspaceRoot: ws, HostWorkspaceRoot: ws, AuditRoot: audit, HostAuditRoot: audit, TaskNetPrefix: "artex-p12-task-", EgressNet: "artex-p12-egress-net"})
	if err := backend.Ping(ctx); err != nil {
		t.Fatal(err)
	}
	taskID := fmt.Sprintf("p12-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_ = backend.Delete(context.Background(), taskID)
		backend.removeNetwork(context.Background(), "artex-p12-egress-net")
	})
	for _, root := range []string{ws, audit} {
		path := filepath.Join(root, taskID)
		if err := os.MkdirAll(path, 0o777); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(path, 0o777)
	}
	runner, err := NewRunnerServer("phase12-probe-token", "phase12", backend)
	if err != nil {
		t.Fatal(err)
	}
	runnerHTTP := httptest.NewServer(runner.Handler())
	defer runnerHTTP.Close()
	client := NewClient(runnerHTTP.URL, "phase12-probe-token")
	identity, err := client.Exec(ctx, taskID, ExecRequest{
		Argv:    []string{"bash", "-c", "id -u; id -g; stat -c '%u:%g %a' /home/exec; grep '^NoNewPrivs:' /proc/self/status; grep '^CapEff:' /proc/self/status; cat /sys/fs/cgroup/memory.max /sys/fs/cgroup/pids.max /sys/fs/cgroup/cpu.max"},
		Workdir: "/workspace", TimeoutMS: 15000, ScopeCIDRs: []string{ip + "/32"},
	})
	if err != nil || identity.ExitCode != 0 || !strings.Contains(identity.Stdout, "10001\n10001\n10001:10001 700") || !strings.Contains(identity.Stdout, "NoNewPrivs:\t1") || !strings.Contains(identity.Stdout, "CapEff:\t0000000000000000") || !strings.Contains(identity.Stdout, "2147483648\n512\n200000 100000") {
		t.Fatalf("worker identity or limits changed: result=%+v err=%v", identity, err)
	}
	standard, err := client.Exec(ctx, taskID, ExecRequest{
		Argv:    []string{"curl", "-sS", "-m", "10", target.URL + "/phase13-normal-worker-path"},
		Workdir: "/workspace", TimeoutMS: 15000, ScopeCIDRs: []string{ip + "/32"},
	})
	if err != nil || standard.ExitCode != 0 || !strings.Contains(standard.Stdout, "PHASE13_NORMAL_PATH") || unrecordedHits.Load() != 1 {
		t.Fatalf("normal worker egress did not reach synthetic target: result=%+v err=%v hits=%d", standard, err, unrecordedHits.Load())
	}
	if count, err := recorder.Count(); err != nil || count != 0 {
		t.Fatalf("normal worker egress unexpectedly used recorder: count=%d err=%v", count, err)
	}
	proxyURL := "http://" + recorderAddr
	result, err := client.Exec(ctx, taskID, ExecRequest{
		Argv:    []string{"curl", "-sS", "-m", "10", "--preproxy", "socks5h://artex-egress-" + taskID + ":1080", "--proxy", proxyURL, target.URL + "/phase12-condition"},
		Workdir: "/workspace", TimeoutMS: 15000, ScopeCIDRs: []string{ip + "/32"},
	})
	if err != nil || result.ExitCode != 0 || !strings.Contains(result.Stdout, "PHASE12_SYNTHETIC_PROOF") || hits.Load() != 1 {
		t.Fatalf("recording chain failed: result=%+v err=%v hits=%d", result, err, hits.Load())
	}
	var exchanges []traffic.ExchangeMeta
	for i := 0; i < 100; i++ {
		exchanges, err = recorder.Search("", 0, 10)
		if err == nil && len(exchanges) > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil || len(exchanges) != 1 || exchanges[0].Status != http.StatusOK {
		t.Fatalf("recorded exchange: %+v err=%v", exchanges, err)
	}
	request, response, err := recorder.Get(exchanges[0].ID)
	if err != nil || !strings.Contains(request, "/phase12-condition") || !strings.Contains(response, "PHASE12_SYNTHETIC_PROOF") {
		t.Fatalf("recorded request/response incomplete: err=%v request=%q response=%q", err, request, response)
	}
	denied, err := client.Exec(ctx, taskID, ExecRequest{
		Argv:    []string{"curl", "-sS", "-m", "10", "--preproxy", "socks5h://artex-egress-" + taskID + ":1080", "--proxy", proxyURL, "http://192.0.2.1/phase12-denied"},
		Workdir: "/workspace", TimeoutMS: 15000, ScopeCIDRs: []string{ip + "/32"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if denied.ExitCode == 0 && strings.Contains(denied.Stdout, "PHASE12_SYNTHETIC_PROOF") {
		t.Fatalf("out-of-scope request reached synthetic target: %+v", denied)
	}
	auditBytes, err := os.ReadFile(finalAudit)
	if err != nil || !strings.Contains(string(auditBytes), `"decision":"deny"`) || !strings.Contains(string(auditBytes), "192.0.2.1") || hits.Load() != 1 {
		t.Fatalf("final egress policy did not deny outside address: err=%v audit=%s hits=%d", err, auditBytes, hits.Load())
	}
	t.Logf("recorded synthetic exchange id=%s status=%d", exchanges[0].ID, exchanges[0].Status)
}
