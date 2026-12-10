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
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/evidence"
	"github.com/Autumn-27/artex/traffic"
)

// TestPodmanScopedCapture uses the actual runner, rootless worker, scoped
// proxy, private Unix ingress, and central index. It is opt-in because it
// needs the Phase 15 proxy image built locally and an isolated host IP.
func TestPodmanScopedCapture(t *testing.T) {
	if os.Getenv("ARTEX_SANDBOX_DOCKER_TEST") != "1" {
		t.Skip("requires rootless Podman")
	}
	ip := os.Getenv("ARTEX_SANDBOX_TEST_TARGET_IP")
	if parsed := net.ParseIP(ip); parsed == nil || parsed.IsLoopback() {
		t.Skip("isolated non-loopback target IP required")
	}
	listener, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	if err != nil {
		t.Fatal(err)
	}
	target := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("PHASE15_SYNTHETIC_REPLY:" + r.URL.Path))
	}))
	target.Listener = listener
	target.Start()
	defer target.Close()
	root := t.TempDir()
	ws, audit := filepath.Join(root, "tasks"), filepath.Join(root, "egress-audit")
	for _, d := range []string{ws, audit} {
		if err := os.MkdirAll(d, 0o777); err != nil {
			t.Fatal(err)
		}
		_ = os.Chmod(d, 0o777)
	}
	tr, err := traffic.Open(filepath.Join(root, "traffic"), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tr.Close()
	backend := NewDockerBackend(DockerConfig{SocketPath: os.Getenv("ARTEX_SANDBOX_TEST_SOCKET"), WorkerImage: DefaultWorkerImage,
		ProxyImage: "artex-egress-proxy:phase15", WorkspaceRoot: ws, HostWorkspaceRoot: ws, AuditRoot: audit, HostAuditRoot: audit,
		TaskNetPrefix: "artex-p15-task-", EgressNet: "artex-p15-egress-net", CaptureEnabled: true})
	runner, err := NewRunnerServer("phase15-test-runner-token", "phase15", backend)
	if err != nil {
		t.Fatal(err)
	}
	rs := httptest.NewServer(runner.Handler())
	defer rs.Close()
	client := NewClient(rs.URL, "phase15-test-runner-token")
	socket := filepath.Join(root, "egress-ingest", "ingest.sock")
	ingest, err := tr.ServeScopedIngest(socket, client.ValidateCaptureLease)
	if err != nil {
		t.Fatal(err)
	}
	defer ingest.Close()
	ids := []string{fmt.Sprintf("p15-a-%d", time.Now().UnixNano()), fmt.Sprintf("p15-b-%d", time.Now().UnixNano())}
	var pg *db.DB
	var pgTasks []*db.Task
	if dsn := os.Getenv("ARTEX_PG_DSN"); dsn != "" {
		pg, err = db.Open(dsn)
		if err != nil {
			t.Fatal(err)
		}
		if err := pg.InitSecrets(podmanSecretDir(t)); err != nil { t.Fatal(err) }
		for i := 0; i < 2; i++ {
			task, err := pg.CreateTask(fmt.Sprintf("phase15 podman task %d", i), "isolated synthetic target", nil, 0, 0)
			if err != nil {
				t.Fatal(err)
			}
			pgTasks = append(pgTasks, task)
			ids[i] = fmt.Sprint(task.ID)
		}
		t.Cleanup(func() {
			for _, task := range pgTasks {
				_, _ = pg.DeleteFindingsByTask(task.ID)
				_ = pg.DeleteTask(task.ID)
			}
			_ = pg.Close()
		})
	}
	t.Cleanup(func() {
		for _, id := range ids {
			_ = backend.Delete(context.Background(), id)
		}
		_ = backend.removeNetwork(context.Background(), "artex-p15-egress-net")
	})
	for _, id := range ids {
		for _, d := range []string{ws, audit} {
			p := filepath.Join(d, id)
			if err := os.MkdirAll(p, 0o777); err != nil {
				t.Fatal(err)
			}
			_ = os.Chmod(p, 0o777)
		}
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			res, err := client.Exec(t.Context(), id, ExecRequest{Argv: []string{"curl", "-sS", "-m", "10", target.URL + fmt.Sprintf("/task-%d", i)}, Workdir: "/workspace", TimeoutMS: 15000, ScopeCIDRs: []string{ip + "/32"}})
			if err != nil {
				errs[i] = err
				return
			}
			if res.ExitCode != 0 || !strings.Contains(res.Stdout, "PHASE15_SYNTHETIC_REPLY") {
				errs[i] = fmt.Errorf("worker result: %+v", res)
			}
		}(i, id)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("task %d: %v", i, err)
		}
	}
	rows, err := tr.Search(ip, 0, 10)
	if err != nil || len(rows) != 2 {
		t.Fatalf("central exchanges=%+v err=%v", rows, err)
	}
	seen := map[string]bool{}
	var capturedA string
	for _, row := range rows {
		owner, scoped, err := tr.ScopedOwner(t.Context(), row.ID)
		if err != nil || !scoped || !owner.Complete {
			t.Fatalf("owner=%+v scoped=%v err=%v", owner, scoped, err)
		}
		req, resp, err := tr.Get(row.ID)
		if err != nil || !strings.Contains(resp, "PHASE15_SYNTHETIC_REPLY") {
			t.Fatalf("stored pair req=%q resp=%q err=%v", req, resp, err)
		}
		seen[owner.TaskID] = true
		if owner.TaskID == ids[0] {
			capturedA = row.ID
		}
	}
	if !seen[ids[0]] || !seen[ids[1]] {
		t.Fatalf("wrong owners: %+v", seen)
	}
	if pg != nil {
		store := evidence.New(pg, tr, filepath.Join(root, "evidence")).AutomatedFor(pgTasks[0].ID)
		ref := []db.TrafficRef{{TrafficID: capturedA, Role: "proof"}}
		in := db.RecordFindingInput{TaskID: pgTasks[0].ID, ExplorationID: pgTasks[0].ExplorationID, Worker: "phase15", VulnClass: "TEST", Name: "Synthetic HTTP finding", Severity: "low", Summary: "isolated test"}
		recorded, err := store.Record(t.Context(), in, ref)
		if err != nil || len(recorded.Traffic.Bindings) != 1 || recorded.Traffic.Bindings[0].Snapshot.SourceTrafficID != capturedA {
			t.Fatalf("Podman exchange binding=%+v err=%v", recorded, err)
		}
		in.TaskID, in.ExplorationID = pgTasks[1].ID, pgTasks[1].ExplorationID
		if _, err := store.Record(t.Context(), in, ref); err == nil {
			t.Fatal("Task B bound Task A Podman capture")
		}
	}
	secrets, err := client.Exec(t.Context(), ids[0], ExecRequest{Argv: []string{"bash", "-c", "env | grep -E 'ARTEX_INGEST|OPENAI_API_KEY|CHATGPT|OAUTH'"}, Workdir: "/workspace", TimeoutMS: 10000, ScopeCIDRs: []string{ip + "/32"}})
	if err != nil || secrets.ExitCode == 0 || secrets.Stdout != "" {
		t.Fatalf("worker received capture or OAuth credential: %+v %v", secrets, err)
	}
	_ = ingest.Close()
	uncaptured, err := client.Exec(t.Context(), ids[0], ExecRequest{Argv: []string{"curl", "-sS", "-m", "10", target.URL + "/ingest-interrupted"}, Workdir: "/workspace", TimeoutMS: 15000, ScopeCIDRs: []string{ip + "/32"}})
	if err != nil || uncaptured.ExitCode != 0 {
		t.Fatalf("ingest outage changed egress: %+v %v", uncaptured, err)
	}
	rows, _ = tr.Search(ip, 0, 10)
	if len(rows) != 2 {
		t.Fatalf("ingest outage wrote evidence: %+v", rows)
	}
	restarted, err := tr.ServeScopedIngest(socket, client.ValidateCaptureLease)
	if err != nil {
		t.Fatal(err)
	}
	defer restarted.Close()
	recovered, err := client.Exec(t.Context(), ids[0], ExecRequest{Argv: []string{"curl", "-sS", "-m", "10", target.URL + "/ingest-recovered"}, Workdir: "/workspace", TimeoutMS: 15000, ScopeCIDRs: []string{ip + "/32"}})
	if err != nil || recovered.ExitCode != 0 {
		t.Fatalf("ingest recovery: %+v %v", recovered, err)
	}
	rows, _ = tr.Search(ip, 0, 10)
	if len(rows) != 3 {
		t.Fatalf("ingest recovery count=%d", len(rows))
	}
	denied, err := client.Exec(t.Context(), ids[0], ExecRequest{Argv: []string{"curl", "-fsS", "-m", "5", "http://192.0.2.1/denied"}, Workdir: "/workspace", TimeoutMS: 10000, ScopeCIDRs: []string{ip + "/32"}})
	if err != nil {
		t.Fatal(err)
	}
	if denied.ExitCode == 0 {
		t.Fatalf("denied destination succeeded: %+v", denied)
	}
	rows, _ = tr.Search("192.0.2.1", 0, 10)
	if len(rows) != 0 {
		t.Fatalf("denied destination recorded success: %+v", rows)
	}
	_, err = client.Kill(t.Context(), ids[0])
	if err != nil {
		t.Fatal(err)
	}
	backend.mu.Lock()
	tc := backend.tasks[ids[0]]
	backend.mu.Unlock()
	tc.leaseMu.RLock()
	token := tc.captureToken
	tc.leaseMu.RUnlock()
	if token != "" {
		t.Fatal("capture lease survived kill")
	}
}
