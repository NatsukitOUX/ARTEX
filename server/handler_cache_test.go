package server

import (
	"net/http/httptest"
	"sync"
	"testing"
)

func TestHandlerCachedWithLiveAuthentication(t *testing.T) {
	s := &Server{}
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			_ = s.Handler()
		})
	}
	wg.Wait()
	if n := testing.AllocsPerRun(100, func() { _ = s.Handler() }); n != 0 {
		t.Fatalf("cached Handler allocated %v times", n)
	}
	// Caching routes must not cache session decisions.
	s.jwtKey = []byte("synthetic-test-signing-key")
	s.applyPasswordVersion(1)
	token, err := signJWTVersion(s.jwtKey, 1)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("GET", "/api/chatgpt-plan/accounts", nil)
	r.Header.Set("Authorization", "Bearer "+token)
	if !s.sessionOK(token) {
		t.Fatal("fresh session rejected")
	}
	w := httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 503 {
		t.Fatalf("fresh session did not reach unavailable store: %d", w.Code)
	}
	s.applyPasswordVersion(2)
	if s.sessionOK(token) {
		t.Fatal("cached handler kept revoked session")
	}
	w = httptest.NewRecorder()
	s.Handler().ServeHTTP(w, r)
	if w.Code != 401 {
		t.Fatalf("cached handler admitted revoked session: %d", w.Code)
	}
}
