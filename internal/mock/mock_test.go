package mock_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/soumik43/match-aggregator/internal/mock"
	"github.com/soumik43/match-aggregator/internal/server"
	"github.com/soumik43/match-aggregator/internal/store"
)

func TestSendPushResendsAfterServerErrorAndEndsInTheWorkedExampleState(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	agg := server.New(st, "provider-a")

	var mu sync.Mutex
	attempts := map[string]int{}
	flaky := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var ev struct {
			DeliveryID string `json:"deliveryId"`
		}
		json.Unmarshal(body, &ev)
		mu.Lock()
		attempts[ev.DeliveryID]++
		n := attempts[ev.DeliveryID]
		mu.Unlock()
		if ev.DeliveryID == "d4" && n == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		agg.ServeHTTP(w, r)
	}))
	defer flaky.Close()

	if err := mock.SendPush(context.Background(), flaky.URL+"/webhooks/provider-a", time.Millisecond, t.Logf); err != nil {
		t.Fatal(err)
	}
	if attempts["d4"] != 2 || attempts["d2"] != 2 || attempts["d3"] != 1 {
		t.Fatalf("attempts %v, want d4 resent once after the 503 and d2 sent twice by the scenario", attempts)
	}

	rec := httptest.NewRecorder()
	agg.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/matches/match-1001", nil))
	var m struct {
		Status string
		Score  struct{ Runs, Wickets int }
	}
	json.Unmarshal(rec.Body.Bytes(), &m)
	if m.Status != "innings_break" || m.Score.Runs != 11 || m.Score.Wickets != 1 {
		t.Fatalf("final state %s, want innings_break 11/1", rec.Body)
	}
}

func TestSendPushMovesOnAfterClientError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	if err := mock.SendPush(context.Background(), srv.URL, time.Millisecond, t.Logf); err != nil {
		t.Fatal(err)
	}
	if got, want := int(calls.Load()), len(mock.PushScenario()); got != want {
		t.Fatalf("%d requests, want %d (one per step, no resends after a 4xx)", got, want)
	}
}
