package texting

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"
)

// When the database guards can't be added, the health check says the module is unhealthy
// instead of leaving it to a log line.
func TestHealthReportsGuardFailure(t *testing.T) {
	db, err := sql.Open("pgx", "postgres://nobody@127.0.0.1:1/none?connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	s := New(Config{DB: db, Core: "http://127.0.0.1:1", HTTP: &http.Client{Timeout: time.Second}})
	h := s.Handler()
	get := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
		return rec
	}
	if rec := get(); rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Fatalf("before the first pass: %d %q", rec.Code, rec.Body.String())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	s.Tick(ctx)
	rec := get()
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "database guards") {
		t.Fatalf("after the guards failed: %d %q", rec.Code, rec.Body.String())
	}
}

// The health check never waits on the guard install: with guardMu held (a guard install
// stuck on a database that hangs), /healthz still answers at once from the last result.
func TestHealthDoesNotWaitOnGuardInstall(t *testing.T) {
	s := New(Config{Core: "http://127.0.0.1:1", HTTP: &http.Client{Timeout: time.Second}})
	h := s.Handler()
	s.guardMu.Lock()
	defer s.guardMu.Unlock()
	for _, failed := range []bool{false, true} {
		s.guardFailed.Store(failed)
		done := make(chan int, 1)
		go func() {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/healthz", nil))
			done <- rec.Code
		}()
		want := http.StatusOK
		if failed {
			want = http.StatusServiceUnavailable
		}
		select {
		case code := <-done:
			if code != want {
				t.Fatalf("failed=%v: got %d, want %d", failed, code, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("failed=%v: /healthz waited on the guard install", failed)
		}
	}
}
