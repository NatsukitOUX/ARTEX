package sandbox

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWorkerTmpfsEngineSelection(t *testing.T) {
	for _, tc := range []struct {
		name, component, wantHome, wantCache string
	}{
		{"podman", "Podman Engine", "rw,nosuid,size=128m,mode=0700,U", "rw,noexec,nosuid,size=64m,mode=0700,U"},
		{"docker", "Docker Engine", "rw,nosuid,size=128m,uid=10001,gid=10001,mode=0700", "rw,noexec,nosuid,size=64m,uid=10001,gid=10001,mode=0700"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/version" {
					t.Errorf("unexpected engine API path %s", r.URL.Path)
				}
				_, _ = w.Write([]byte(`{"Components":[{"Name":"` + tc.component + `"}]}`))
			}))
			defer srv.Close()
			b := NewDockerBackend(DockerConfig{})
			tr := b.http.Transport.(*http.Transport)
			tr.DialContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", strings.TrimPrefix(srv.URL, "http://"))
			}
			gotPodman, err := b.podmanEngine(t.Context())
			if err != nil || gotPodman != (tc.name == "podman") {
				t.Fatalf("engine detection: podman=%v err=%v", gotPodman, err)
			}
			home, cache := privateWorkerTmpfs(gotPodman)
			if home != tc.wantHome || cache != tc.wantCache {
				t.Fatalf("tmpfs: home=%q cache=%q", home, cache)
			}
		})
	}
}
