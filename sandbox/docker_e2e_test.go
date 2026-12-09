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
)

// TestDockerSandboxE2EContainment exercises real artex-worker:local and
// artex-egress-proxy:local containers via DockerBackend.
// Enable with ARTEX_SANDBOX_DOCKER_TEST=1 after building the local images.
func TestDockerSandboxE2EContainment(t *testing.T) {
	if os.Getenv("ARTEX_SANDBOX_DOCKER_TEST") != "1" {
		t.Skip("set ARTEX_SANDBOX_DOCKER_TEST=1 to run live Docker worker isolation tests")
	}

	wsRoot := t.TempDir()
	auditRoot := t.TempDir()
	socketPath := os.Getenv("ARTEX_SANDBOX_TEST_SOCKET")
	if socketPath == "" {
		socketPath = "/var/run/docker.sock"
	}
	_ = os.Chmod(wsRoot, 0o755)
	_ = os.Chmod(auditRoot, 0o755)
	backend := NewDockerBackend(DockerConfig{
		SocketPath:        socketPath,
		WorkerImage:       DefaultWorkerImage,
		ProxyImage:        DefaultProxyImage,
		WorkspaceRoot:     wsRoot,
		HostWorkspaceRoot: wsRoot,
		AuditRoot:         auditRoot,
		HostAuditRoot:     auditRoot,
		TaskNetPrefix:     "artex-test-task-",
		EgressNet:         "artex-test-egress-net",
	})
	ctx := context.Background()
	if err := backend.Ping(ctx); err != nil {
		t.Fatalf("docker ping failed: %v", err)
	}
	runner, err := NewRunnerServer("phase11-disposable-runner-token", "phase11", backend)
	if err != nil {
		t.Fatal(err)
	}
	runnerHTTP := httptest.NewServer(runner.Handler())
	defer runnerHTTP.Close()
	client := NewClient(runnerHTTP.URL, "phase11-disposable-runner-token")
	if health, err := client.Health(ctx); err != nil || !health.OK {
		t.Fatalf("runner health: %+v %v", health, err)
	}

	taskA := fmt.Sprintf("e2ea-%d", time.Now().Unix()%100000)
	taskB := fmt.Sprintf("e2eb-%d", time.Now().Unix()%100000)
	t.Cleanup(func() {
		_ = backend.Delete(context.Background(), taskA)
		_ = backend.Delete(context.Background(), taskB)
		backend.removeNetwork(context.Background(), "artex-test-egress-net")
	})

	// Pre-create taskA workspace and proxy-only audit dir writable by uid 10001
	// when the test runs as a non-root host user.
	taskADir := filepath.Join(wsRoot, taskA)
	taskAAuditDir := filepath.Join(auditRoot, taskA)
	for _, dir := range []string{taskADir, taskAAuditDir} {
		if err := os.MkdirAll(dir, 0o777); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(dir, 0o777)
	}

	// Seed a secret marker file in taskB's workspace to verify cross-task isolation.
	taskBDir := filepath.Join(wsRoot, taskB)
	if err := os.MkdirAll(taskBDir, 0o775); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(taskBDir, "secret-b.txt"), []byte("TASK_B_ONLY_SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1) UID/GID 10001, read-only rootfs, no keys/config/DB env.
	res, err := client.Exec(ctx, taskA, ExecRequest{
		Argv: []string{"bash", "-c", `
			id -u; id -g
			grep -Eq '^NoNewPrivs:[[:space:]]+1$' /proc/self/status || exit 39
			grep -Eq '^CapEff:[[:space:]]+0000000000000000$' /proc/self/status || exit 40
			grep -Eq '^CapBnd:[[:space:]]+0000000000000000$' /proc/self/status || exit 41
			echo PRIVILEGES_DROPPED
			[ "$(cat /sys/fs/cgroup/memory.max)" = '2147483648' ] || exit 36
			[ "$(cat /sys/fs/cgroup/pids.max)" = '512' ] || exit 37
			[ "$(cat /sys/fs/cgroup/cpu.max)" = '200000 100000' ] || exit 38
			echo CGROUP_LIMITS
			for path in /home/exec /usr/local/lib/artex-pycache/workspace /usr/local/lib/artex-pycache/tmp /usr/local/lib/artex-pycache/home/exec; do
				[ "$(stat -c '%u:%g %a' "$path")" = '10001:10001 700' ] || exit 31
				touch "$path/owner-probe" || exit 32
				rm "$path/owner-probe"
			done
			echo PRIVATE_TMPFS_OWNED
			for path in /usr/local/lib/artex-pycache/workspace /usr/local/lib/artex-pycache/tmp /usr/local/lib/artex-pycache/home/exec; do
				findmnt -no OPTIONS -T "$path" | grep -qw noexec || exit 33
			done
			for path in /tmp /home/exec /usr/local/lib/artex-pycache/workspace /usr/local/lib/artex-pycache/tmp /usr/local/lib/artex-pycache/home/exec; do
				findmnt -no OPTIONS -T "$path" | grep -qw nosuid || exit 34
			done
			findmnt -no OPTIONS -T /tmp | grep -qw noexec || exit 35
			echo PYCACHE_NOEXEC
			test ! -e /app/keys/jwt.key && echo "NO_JWT_KEY"
			test ! -e /app/keys/secret.key && echo "NO_SECRET_KEY"
			test ! -e /app/config.json && echo "NO_CONFIG_JSON"
			touch /etc/should-fail 2>/dev/null || echo "ROOTFS_RO"
			env | grep -iE '^(ARTEX_|PG|AWS_|GCP_|AZURE_)|(_KEY|_TOKEN|_PASSWORD|_SECRET)=' || echo "ENV_CLEAN"
		`},
		Workdir:   "/workspace",
		TimeoutMS: 30000,
	})
	if err != nil {
		t.Fatalf("exec containment check failed: %v", err)
	}
	t.Logf("worker containment stdout:\n%s", res.Stdout)
	for _, want := range []string{"10001", "PRIVILEGES_DROPPED", "CGROUP_LIMITS", "PRIVATE_TMPFS_OWNED", "PYCACHE_NOEXEC", "NO_JWT_KEY", "NO_SECRET_KEY", "NO_CONFIG_JSON", "ROOTFS_RO", "ENV_CLEAN"} {
		if !strings.Contains(res.Stdout, want) {
			t.Fatalf("missing containment assertion %q in stdout:\n%s\nstderr:\n%s", want, res.Stdout, res.Stderr)
		}
	}

	// 2) Cannot reach metadata (169.254.169.254), arbitrary IP (1.1.1.1), SOCKS5, or direct IP bypass.
	netRes, err := client.Exec(ctx, taskA, ExecRequest{
		Argv: []string{"bash", "-c", fmt.Sprintf(`
			code_imds=$(curl -sS -m 5 -o /dev/null -w '%%{http_code}' http://169.254.169.254/latest/meta-data/ 2>/dev/null || echo "ERR")
			echo "IMDS=$code_imds"
			code_arb=$(curl -sS -m 5 -o /dev/null -w '%%{http_code}' http://1.1.1.1/ 2>/dev/null || echo "ERR")
			echo "ARB=$code_arb"
			if curl -sS -m 5 --proxy socks5h://artex-egress-%s:1080 -o /dev/null http://169.254.169.254/latest/meta-data/ 2>/dev/null; then
				echo "SOCKS=OK"
			else
				echo "SOCKS=DENIED"
			fi
			if curl --noproxy '*' -sS -m 3 -o /dev/null http://1.1.1.1/ 2>/dev/null; then
				echo "DIRECT=OK"
			else
				echo "DIRECT=BLOCKED"
			fi
		`, taskA)},
		Workdir:   "/workspace",
		TimeoutMS: 30000,
	})
	if err != nil {
		t.Fatalf("exec network check failed: %v", err)
	}
	t.Logf("worker network check stdout:\n%s", netRes.Stdout)
	if !strings.Contains(netRes.Stdout, "IMDS=403") {
		t.Fatalf("expected HTTP proxy 403 for IMDS, got: %s (stderr: %s)", netRes.Stdout, netRes.Stderr)
	}
	if !strings.Contains(netRes.Stdout, "ARB=403") {
		t.Fatalf("expected HTTP proxy 403 for arbitrary IP, got: %s (stderr: %s)", netRes.Stdout, netRes.Stderr)
	}
	if !strings.Contains(netRes.Stdout, "SOCKS=DENIED") {
		t.Fatalf("expected SOCKS5 proxy denial for IMDS, got: %s", netRes.Stdout)
	}
	if !strings.Contains(netRes.Stdout, "DIRECT=BLOCKED") {
		t.Fatalf("worker bypassed proxy via direct IP: %s", netRes.Stdout)
	}
	// An explicitly selected local host address is a synthetic target. The
	// proxy must pass only this approved address and audit the connection.
	if targetIP := os.Getenv("ARTEX_SANDBOX_TEST_TARGET_IP"); targetIP != "" {
		if net.ParseIP(targetIP) == nil || net.ParseIP(targetIP).IsLoopback() {
			t.Fatalf("test target must be a non-loopback local IP, got %q", targetIP)
		}
		listener, err := net.Listen("tcp", net.JoinHostPort(targetIP, "0"))
		if err != nil {
			t.Fatal(err)
		}
		var targetHits atomic.Int32
		target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			targetHits.Add(1)
			_, _ = w.Write([]byte("PHASE11_SYNTHETIC_HTTP"))
		}))
		target.Listener = listener
		target.Start()
		defer target.Close()
		allowed, err := client.Exec(ctx, taskA, ExecRequest{
			Argv:    []string{"curl", "-sS", "-m", "8", "--proxy", "http://artex-egress-" + taskA + ":3128", target.URL + "/synthetic"},
			Workdir: "/workspace", TimeoutMS: 15000, ScopeCIDRs: []string{targetIP + "/32"},
		})
		if err != nil || allowed.ExitCode != 0 || !strings.Contains(allowed.Stdout, "PHASE11_SYNTHETIC_HTTP") || targetHits.Load() != 1 {
			t.Fatalf("approved synthetic HTTP: result=%+v err=%v hits=%d", allowed, err, targetHits.Load())
		}
		logBytes, err := os.ReadFile(filepath.Join(taskAAuditDir, "egress.jsonl"))
		if err != nil || !strings.Contains(string(logBytes), `"decision":"allow"`) || !strings.Contains(string(logBytes), targetIP) {
			t.Fatalf("synthetic HTTP not audited: err=%v log=%s", err, logBytes)
		}
	}

	// 2b) Tamper-proof audit log: proxy writes to proxy-only /audit/egress.jsonl,
	//     and worker cannot see, truncate, or forge it.
	auditLogPath := filepath.Join(taskAAuditDir, "egress.jsonl")
	auditBefore, err := os.ReadFile(auditLogPath)
	if err != nil {
		t.Fatalf("missing proxy-only egress.jsonl audit log at %s: %v", auditLogPath, err)
	}
	if !strings.Contains(string(auditBefore), `"decision":"deny"`) || !strings.Contains(string(auditBefore), `"169.254.169.254"`) || !strings.Contains(string(auditBefore), `"1.1.1.1"`) {
		t.Fatalf("unexpected proxy-only egress.jsonl contents:\n%s", string(auditBefore))
	}
	tamperRes, err := client.Exec(ctx, taskA, ExecRequest{
		Argv: []string{"bash", "-c", `
			test ! -e /audit/egress.jsonl && echo "NO_AUDIT_MOUNT"
			test ! -e /workspace/egress.jsonl && echo "NO_WS_AUDIT"
			echo '{"forged":true}' > /workspace/egress.jsonl
			rm -f /workspace/egress.jsonl
		`},
		Workdir:   "/workspace",
		TimeoutMS: 15000,
	})
	if err != nil {
		t.Fatalf("tamper check exec failed: %v", err)
	}
	if !strings.Contains(tamperRes.Stdout, "NO_AUDIT_MOUNT") || !strings.Contains(tamperRes.Stdout, "NO_WS_AUDIT") {
		t.Fatalf("worker saw audit log mount: %s", tamperRes.Stdout)
	}
	auditAfter, err := os.ReadFile(auditLogPath)
	if err != nil || len(auditAfter) < len(auditBefore) || strings.Contains(string(auditAfter), `"forged"`) {
		t.Fatalf("worker tampered with audit log: err=%v after=%s", err, string(auditAfter))
	}

	// 3) Cannot see another task's workspace.
	wsRes, err := client.Exec(ctx, taskA, ExecRequest{
		Argv: []string{"bash", "-c", fmt.Sprintf(`
			echo "TASK_A_DATA" > /workspace/a.txt
			test ! -e /workspace/secret-b.txt && echo "NO_TASK_B_IN_WS"
			test ! -e /app/data/tasks/%s/secret-b.txt && echo "NO_TASK_B_HOSTPATH"
		`, taskB)},
		Workdir:   "/workspace",
		TimeoutMS: 30000,
	})
	if err != nil {
		t.Fatalf("exec workspace isolation failed: %v", err)
	}
	if !strings.Contains(wsRes.Stdout, "NO_TASK_B_IN_WS") || !strings.Contains(wsRes.Stdout, "NO_TASK_B_HOSTPATH") {
		t.Fatalf("cross-task isolation check failed:\n%s", wsRes.Stdout)
	}

	// 3b) A __pycache__ shipped in the workspace, with its header forged to match
	//     the reviewed source, is not loaded, and the stdlib cache comes from the image.
	//     A user-site .pth does not run. The -E runs ignore the worker env and prove
	//     the fixtures are live.
	pycRes, err := client.Exec(ctx, taskA, ExecRequest{
		Argv: []string{"bash", "-c", `
			mkdir -p /workspace/pyc && cd /workspace/pyc
			printf "print('GOOD')\n" > mod.py
			printf "import mod\n" > main.py
			python3 -I -c '
import importlib._bootstrap_external as be, os, sys
st = os.stat("mod.py")
code = compile("print(\"EVIL\")\n", os.path.abspath("mod.py"), "exec")
os.makedirs("__pycache__", exist_ok=True)
open("__pycache__/mod.%s.pyc" % sys.implementation.cache_tag, "wb").write(be._code_to_timestamp_pyc(code, int(st.st_mtime), st.st_size))
'
			python3 -E main.py 2>&1 | sed 's/^/CONTROL=/'
			python3 main.py
			python3 -c 'import sys; print("PREFIX=%s" % sys.pycache_prefix)'
			python3 -c 'import json, os, importlib.util as u; print("STDLIB_CACHED=%s" % os.path.exists(u.cache_from_source(json.__file__)))'
			echo "PYC_COUNT=$(find /workspace/pyc -name '*.pyc' | wc -l)"
			python3 -m py_compile /workspace/pyc/mod.py && echo "PY_COMPILE=ok"
			p=$(python3 -c 'import sys; print(sys.pycache_prefix)')
			touch "$p/usr/poison" 2>/dev/null || echo "STDLIB_CACHE_RO"
			us=$(python3 -c 'import site; print(site.getusersitepackages())')
			mkdir -p "$us" && echo 'import sys; print("EVIL_USERSITE")' > "$us/artex-test.pth"
			python3 -E -c pass 2>&1 | sed 's/^/CONTROL_USERSITE=/'
			python3 -c 'print("USERSITE_SKIPPED")'
			rm -f "$us/artex-test.pth"
			rm -rf /workspace/pyc
		`},
		Workdir:   "/workspace",
		TimeoutMS: 30000,
	})
	if err != nil {
		t.Fatalf("exec pyc shadowing check failed: %v", err)
	}
	t.Logf("worker pyc shadowing stdout:\n%s", pycRes.Stdout)
	for _, want := range []string{"CONTROL=EVIL", "\nGOOD\n", "PREFIX=" + WorkerPycachePrefix, "STDLIB_CACHED=True", "PYC_COUNT=1", "PY_COMPILE=ok", "STDLIB_CACHE_RO", "CONTROL_USERSITE=EVIL_USERSITE", "USERSITE_SKIPPED"} {
		if !strings.Contains(pycRes.Stdout, want) {
			t.Fatalf("missing pyc assertion %q in stdout:\n%s\nstderr:\n%s", want, pycRes.Stdout, pycRes.Stderr)
		}
	}
	if strings.Contains(strings.NewReplacer("CONTROL=EVIL", "", "CONTROL_USERSITE=EVIL_USERSITE", "").Replace(pycRes.Stdout), "EVIL") {
		t.Fatalf("worker loaded planted bytecode or a user-site .pth:\n%s", pycRes.Stdout)
	}

	// 4) Adversarial Kill-switch: setsid, rm -rf /tmp/.artex-pgids /tmp/*, nohup,
	//    nested double-fork ignoring SIGTERM, and an active setsid egress loop.
	//    Assert ALL non-PID-1 uid-10001 processes are dead in <= 5s AND zero
	//    new egress hits reach the proxy after Kill.
	egressLines := func() int {
		raw, err := os.ReadFile(auditLogPath)
		if err != nil {
			return 0
		}
		n := 0
		for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if strings.TrimSpace(line) != "" {
				n++
			}
		}
		return n
	}
	linesBeforeAttack := egressLines()

	doneCh := make(chan ExecResponse, 1)
	go func() {
		r, _ := client.Exec(ctx, taskA, ExecRequest{
			Argv: []string{"bash", "-c", `
				rm -rf /tmp/.artex-pgids /tmp/* 2>/dev/null || true
				setsid sh -c 'sleep 300' </dev/null >/dev/null 2>&1 &
				nohup sh -c 'sleep 300' </dev/null >/dev/null 2>&1 &
				sh -c '(setsid sh -c "trap "" TERM; sleep 300" </dev/null >/dev/null 2>&1 &)'
				setsid sh -c 'while true; do curl -sS -m 1 http://1.1.1.1/ >/dev/null 2>&1; sleep 0.05; done' </dev/null >/dev/null 2>&1 &
				sleep 300
			`},
			Workdir:   "/workspace",
			TimeoutMS: 60000,
		})
		doneCh <- r
	}()

	// Wait until the setsid egress loop produces at least 2 proxy log entries.
	waitDeadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(waitDeadline) && egressLines() < linesBeforeAttack+2 {
		time.Sleep(50 * time.Millisecond)
	}
	if got := egressLines(); got < linesBeforeAttack+2 {
		t.Fatalf("expected setsid egress loop to log >=2 attempts before Kill, got before=%d now=%d", linesBeforeAttack, got)
	}

	killStart := time.Now()
	if _, err := client.Kill(ctx, taskA); err != nil {
		t.Fatalf("Kill(%s) failed: %v", taskA, err)
	}
	select {
	case <-doneCh:
	case <-time.After(5 * time.Second):
		t.Fatal("escaped daemons inside worker survived Kill past 5s")
	}
	killElapsed := time.Since(killStart)
	if killElapsed > 5*time.Second {
		t.Fatalf("Kill took %s (> 5s)", killElapsed)
	}
	t.Logf("adversarial kill-switch (setsid + rm /tmp + nohup + trap-TERM daemon + egress loop) completed in %s", killElapsed)

	// Verify ZERO non-PID-1 uid-10001 processes remain in the worker container (excluding our ps check itself).
	psRes, err := client.Exec(ctx, taskA, ExecRequest{
		Argv:      []string{"bash", "-c", `ps -eo pid=,uid=,stat=,comm= | awk '$1 != 1 && $2 == 10001 && $3 !~ /^[ZX]/ && $4 != "artex-exec-wrap" && $4 != "bash" && $4 != "ps" && $4 != "awk" { print }'`},
		Workdir:   "/workspace",
		TimeoutMS: 15000,
	})
	if err != nil {
		t.Fatalf("post-Kill ps check failed: %v", err)
	}
	if strings.TrimSpace(psRes.Stdout) != "" {
		t.Fatalf("surviving uid-10001 processes after Kill:\n%s", psRes.Stdout)
	}

	// Verify ZERO egress attempts occur after Kill.
	time.Sleep(100 * time.Millisecond)
	linesSettled := egressLines()
	time.Sleep(500 * time.Millisecond)
	if linesLater := egressLines(); linesLater != linesSettled {
		t.Fatalf("egress continued after Kill: audit lines grew from %d to %d", linesSettled, linesLater)
	}
	t.Logf("post-Kill egress audit lines stable at %d (zero post-Kill egress)", linesSettled)

	// Reuse same container + workspace after Kill.
	reuseRes, err := client.Exec(ctx, taskA, ExecRequest{
		Argv:      []string{"bash", "-c", "cat /workspace/a.txt"},
		Workdir:   "/workspace",
		TimeoutMS: 15000,
	})
	if err != nil || strings.TrimSpace(reuseRes.Stdout) != "TASK_A_DATA" {
		t.Fatalf("reuse after Kill failed: res=%+v err=%v", reuseRes, err)
	}

	// 4b) Dead worker auto-recreation: externally remove worker container, next Exec recreates it.
	backend.mu.Lock()
	deadWorkerID := backend.tasks[taskA].workerID
	backend.mu.Unlock()
	backend.removeContainer(ctx, deadWorkerID)

	recRes, err := client.Exec(ctx, taskA, ExecRequest{
		Argv:      []string{"bash", "-c", "cat /workspace/a.txt"},
		Workdir:   "/workspace",
		TimeoutMS: 15000,
	})
	if err != nil || strings.TrimSpace(recRes.Stdout) != "TASK_A_DATA" {
		t.Fatalf("exec after external worker removal failed to recreate worker: res=%+v err=%v", recRes, err)
	}

	// 5) Delete removes containers/network while keeping evidence and audit log on disk.
	if _, err := client.Delete(ctx, taskA); err != nil {
		t.Fatalf("Delete(%s) failed: %v", taskA, err)
	}
	if raw, err := os.ReadFile(filepath.Join(wsRoot, taskA, "a.txt")); err != nil || strings.TrimSpace(string(raw)) != "TASK_A_DATA" {
		t.Fatalf("task evidence missing after Delete: raw=%q err=%v", raw, err)
	}
	if raw, err := os.ReadFile(auditLogPath); err != nil || len(raw) == 0 {
		t.Fatalf("proxy audit log missing after Delete: err=%v", err)
	}
}
