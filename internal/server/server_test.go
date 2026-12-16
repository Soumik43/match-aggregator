package server_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/soumik43/match-aggregator/internal/server"
	"github.com/soumik43/match-aggregator/internal/store"
)

func newServer(t *testing.T) *httptest.Server {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(server.New(st, "provider-a"))
	t.Cleanup(func() {
		srv.Close()
		st.Close()
	})
	return srv
}

func snapEvent(delivery string, seq, rev, runs, wickets int, overs string) string {
	return fmt.Sprintf(`{"provider":"provider-a","deliveryId":%q,"occurredAt":"2026-10-22T14:03:11.000Z",
		"providerMatchId":"a-match-1001","snapshot":{"sequence":%d,"revision":%d,"status":"live",
		"innings":1,"runs":%d,"wickets":%d,"overs":%q}}`, delivery, seq, rev, runs, wickets, overs)
}

type pushResult struct {
	Duplicate       bool `json:"duplicate"`
	SnapshotApplied bool `json:"snapshotApplied"`
}

func push(t *testing.T, srv *httptest.Server, body string) (int, pushResult) {
	t.Helper()
	resp, err := http.Post(srv.URL+"/webhooks/provider-a", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var res pushResult
	json.NewDecoder(resp.Body).Decode(&res)
	return resp.StatusCode, res
}

type score struct {
	Source  *string `json:"source"`
	Status  string  `json:"status"`
	Runs    *int64  `json:"runs"`
	Wickets *int64  `json:"wickets"`
	Overs   *string `json:"overs"`
	AsOf    *string `json:"asOf"`
}

func getScore(t *testing.T, srv *httptest.Server, matchID string) (int, score) {
	t.Helper()
	resp, err := http.Get(srv.URL + "/matches/" + matchID + "/score")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var sc score
	json.NewDecoder(resp.Body).Decode(&sc)
	return resp.StatusCode, sc
}

func runs(sc score) string {
	if sc.Runs == nil || sc.Wickets == nil || sc.Overs == nil {
		return "none"
	}
	return fmt.Sprintf("%d/%d in %s", *sc.Runs, *sc.Wickets, *sc.Overs)
}

func TestSnapshotRules(t *testing.T) {
	srv := newServer(t)
	steps := []struct {
		name      string
		body      string
		applied   bool
		duplicate bool
		want      string
	}{
		{"ordered d1", snapEvent("d1", 1, 1, 4, 0, "0.4"), true, false, "4/0 in 0.4"},
		{"ordered d2", snapEvent("d2", 2, 1, 4, 1, "0.5"), true, false, "4/1 in 0.5"},
		{"repeated d2", snapEvent("d2", 2, 1, 4, 1, "0.5"), false, true, "4/1 in 0.5"},
		{"d4 arrives before d3", snapEvent("d4", 4, 1, 10, 1, "1.1"), true, false, "10/1 in 1.1"},
		{"delayed older d3", snapEvent("d3", 3, 1, 8, 1, "1.0"), false, false, "10/1 in 1.1"},
		{"equal tuple is not newer", snapEvent("d5", 4, 1, 10, 1, "1.1"), false, false, "10/1 in 1.1"},
		{"score correction (4,2)", snapEvent("d6", 4, 2, 11, 1, "1.1"), true, false, "11/1 in 1.1"},
	}
	for i, s := range steps {
		code, res := push(t, srv, s.body)
		if code != http.StatusOK || res.SnapshotApplied != s.applied || res.Duplicate != s.duplicate {
			t.Fatalf("step %d %s: got %d applied=%v duplicate=%v, want 200 applied=%v duplicate=%v",
				i+1, s.name, code, res.SnapshotApplied, res.Duplicate, s.applied, s.duplicate)
		}
		_, sc := getScore(t, srv, "match-1001")
		if got := runs(sc); got != s.want {
			t.Fatalf("step %d %s: score %s, want %s", i+1, s.name, got, s.want)
		}
	}
}

func TestRepeatedDeliveryIDWithDifferentBodyChangesNothing(t *testing.T) {
	srv := newServer(t)
	push(t, srv, snapEvent("d1", 1, 1, 4, 0, "0.4"))
	code, res := push(t, srv, snapEvent("d1", 5, 1, 30, 2, "3.2"))
	if code != http.StatusOK || !res.Duplicate || res.SnapshotApplied {
		t.Fatalf("got %d %+v, want 200 duplicate", code, res)
	}
	if _, sc := getScore(t, srv, "match-1001"); runs(sc) != "4/0 in 0.4" {
		t.Fatalf("score %s, want 4/0 in 0.4", runs(sc))
	}
}

func TestWebhookRejectsWithoutStoring(t *testing.T) {
	srv := newServer(t)
	valid := snapEvent("d1", 1, 1, 4, 0, "0.4")
	cases := []struct {
		name string
		body string
		want int
	}{
		{"malformed JSON", `{"provider":`, http.StatusBadRequest},
		{"missing deliveryId", strings.Replace(valid, `"deliveryId":"d1",`, "", 1), http.StatusBadRequest},
		{"wrong provider", strings.Replace(valid, `"provider":"provider-a"`, `"provider":"provider-b"`, 1), http.StatusBadRequest},
		{"no snapshot", `{"provider":"provider-a","deliveryId":"d1","providerMatchId":"a-match-1001"}`, http.StatusBadRequest},
		{"unknown status", strings.Replace(valid, `"live"`, `"paused"`, 1), http.StatusBadRequest},
		{"revision 0", strings.Replace(valid, `"revision":1`, `"revision":0`, 1), http.StatusBadRequest},
		{"missing runs", strings.Replace(valid, `"runs":4,`, "", 1), http.StatusBadRequest},
		{"fractional runs", strings.Replace(valid, `"runs":4`, `"runs":4.5`, 1), http.StatusBadRequest},
		{"unknown match", strings.Replace(valid, "a-match-1001", "a-match-9999", 1), http.StatusUnprocessableEntity},
	}
	for _, c := range cases {
		if code, _ := push(t, srv, c.body); code != c.want {
			t.Errorf("%s: got %d, want %d", c.name, code, c.want)
		}
	}
	if _, sc := getScore(t, srv, "match-1001"); sc.Source != nil || sc.Status != "scheduled" {
		t.Fatalf("rejected messages were stored: %+v", sc)
	}
	if code, _ := push(t, srv, valid); code != http.StatusOK {
		t.Fatalf("d1 after rejections: got %d, want 200 (a rejected delivery must not be recorded)", code)
	}
}

func TestScoreBeforeAnyDataAndUnknownMatch(t *testing.T) {
	srv := newServer(t)
	code, sc := getScore(t, srv, "match-1001")
	if code != http.StatusOK || sc.Status != "scheduled" || sc.Source != nil || sc.Runs != nil {
		t.Fatalf("got %d %+v, want 200 scheduled with null score", code, sc)
	}
	if code, _ := getScore(t, srv, "match-9999"); code != http.StatusNotFound {
		t.Fatalf("unknown match: got %d, want 404", code)
	}
}

func TestScoreCarriesProviderTime(t *testing.T) {
	srv := newServer(t)
	push(t, srv, snapEvent("d1", 1, 1, 4, 0, "0.4"))
	_, sc := getScore(t, srv, "match-1001")
	if sc.Source == nil || *sc.Source != "provider-a" || sc.AsOf == nil || *sc.AsOf != "2026-10-22T14:03:11.000Z" {
		t.Fatalf("got %+v, want source provider-a and asOf from occurredAt", sc)
	}
}
