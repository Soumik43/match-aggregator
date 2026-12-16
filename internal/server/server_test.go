package server_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/soumik43/match-aggregator/internal/mock"
	"github.com/soumik43/match-aggregator/internal/server"
	"github.com/soumik43/match-aggregator/internal/store"
)

func newServer(t *testing.T, primary string) *httptest.Server {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(server.New(st, primary))
	t.Cleanup(func() {
		srv.Close()
		st.Close()
	})
	return srv
}

type pushResult struct {
	Duplicate         bool `json:"duplicate"`
	SnapshotApplied   bool `json:"snapshotApplied"`
	CommentaryApplied bool `json:"commentaryApplied"`
}

func push(t *testing.T, srv *httptest.Server, body []byte) (int, pushResult) {
	t.Helper()
	code, res, err := post(srv, body)
	if err != nil {
		t.Fatal(err)
	}
	return code, res
}

// post is push without t, so it is safe to call from goroutines other than the test's own.
func post(srv *httptest.Server, body []byte) (int, pushResult, error) {
	resp, err := http.Post(srv.URL+"/webhooks/provider-a", "application/json", bytes.NewReader(body))
	if err != nil {
		return 0, pushResult{}, err
	}
	defer resp.Body.Close()
	var res pushResult
	err = json.NewDecoder(resp.Body).Decode(&res)
	return resp.StatusCode, res, err
}

func get(t *testing.T, srv *httptest.Server, path string, v any) int {
	t.Helper()
	resp, err := http.Get(srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(resp.Body).Decode(v); err != nil {
		t.Fatalf("GET %s: %v", path, err)
	}
	return resp.StatusCode
}

type score struct {
	Source  *string `json:"source"`
	Status  string  `json:"status"`
	Runs    *int64  `json:"runs"`
	Wickets *int64  `json:"wickets"`
	Overs   *string `json:"overs"`
	AsOf    *string `json:"asOf"`
}

// summary renders a score as "runs/wickets in overs (status)".
func (sc score) summary() string {
	if sc.Runs == nil {
		return "none (" + sc.Status + ")"
	}
	return fmt.Sprintf("%d/%d in %s (%s)", *sc.Runs, *sc.Wickets, *sc.Overs, sc.Status)
}

type commentary struct {
	Source *string `json:"source"`
	Items  []struct {
		BallID     string `json:"ballId"`
		Revision   int64  `json:"revision"`
		Text       string `json:"text"`
		OccurredAt string `json:"occurredAt"`
	} `json:"items"`
}

// ids renders the list as "b1 b2:rev2 ...", so order, duplicates and corrections all show.
func (c commentary) ids() string {
	var parts []string
	for _, it := range c.Items {
		if it.Revision > 1 {
			parts = append(parts, fmt.Sprintf("%s:rev%d", it.BallID, it.Revision))
		} else {
			parts = append(parts, it.BallID)
		}
	}
	return strings.Join(parts, " ")
}

func (c commentary) text(ballID string) string {
	for _, it := range c.Items {
		if it.BallID == ballID {
			return it.Text
		}
	}
	return ""
}

func TestPushWorkedExample(t *testing.T) {
	srv := newServer(t, "provider-a")
	want := []struct {
		dup, snap, comm bool
		score, balls    string
	}{
		{false, true, true, "4/0 in 0.4 (live)", "b1"},
		{false, true, true, "4/1 in 0.5 (live)", "b1 b2"},
		{true, false, false, "4/1 in 0.5 (live)", "b1 b2"},
		{false, true, true, "10/1 in 1.1 (live)", "b1 b2 b4"},
		{false, false, true, "10/1 in 1.1 (live)", "b1 b2 b3 b4"},
		{false, false, true, "10/1 in 1.1 (live)", "b1 b2:rev2 b3 b4"},
		{false, true, false, "11/1 in 1.1 (live)", "b1 b2:rev2 b3 b4"},
		{false, true, false, "11/1 in 1.1 (innings_break)", "b1 b2:rev2 b3 b4"},
	}
	steps := mock.PushScenario()
	if len(steps) != len(want) {
		t.Fatalf("push scenario has %d steps, test expects %d", len(steps), len(want))
	}
	for i, step := range steps {
		w := want[i]
		code, res := push(t, srv, step.Event)
		if code != http.StatusOK || res != (pushResult{w.dup, w.snap, w.comm}) {
			t.Fatalf("step %d %s: got %d %+v, want 200 %+v", i+1, step.Name, code, res, pushResult{w.dup, w.snap, w.comm})
		}
		var sc score
		get(t, srv, "/matches/match-1001/score", &sc)
		var c commentary
		get(t, srv, "/matches/match-1001/commentary", &c)
		if sc.summary() != w.score || c.ids() != w.balls {
			t.Fatalf("step %d %s: got %s [%s], want %s [%s]", i+1, step.Name, sc.summary(), c.ids(), w.score, w.balls)
		}
	}
	var c commentary
	get(t, srv, "/matches/match-1001/commentary", &c)
	if got := c.text("b2"); got != "out, review stays out" {
		t.Fatalf("b2 text %q, want the corrected text", got)
	}
}

func event(delivery, snapshot, ball string) []byte {
	body := fmt.Sprintf(`{"provider":"provider-a","deliveryId":%q,"occurredAt":"2026-10-22T14:03:11.000Z","providerMatchId":"a-match-1001"`, delivery)
	if snapshot != "" {
		body += `,"snapshot":` + snapshot
	}
	if ball != "" {
		body += `,"commentary":` + ball
	}
	return []byte(body + "}")
}

func snap(seq, rev, runs int) string {
	return fmt.Sprintf(`{"sequence":%d,"revision":%d,"status":"live","innings":1,"runs":%d,"wickets":0,"overs":"0.%d"}`, seq, rev, runs, seq)
}

func ball(id string, seq, rev int, text string) string {
	return fmt.Sprintf(`{"ballId":%q,"sequence":%d,"revision":%d,"innings":1,"over":0,"ball":%d,"text":%q}`, id, seq, rev, seq, text)
}

func TestRepeatedDeliveryIDWithDifferentBodyChangesNothing(t *testing.T) {
	srv := newServer(t, "provider-a")
	push(t, srv, event("d1", snap(1, 1, 4), ball("b1", 1, 1, "four")))
	code, res := push(t, srv, event("d1", snap(5, 1, 30), ball("b1", 1, 2, "rewritten")))
	if code != http.StatusOK || res != (pushResult{Duplicate: true}) {
		t.Fatalf("got %d %+v, want 200 duplicate with nothing applied", code, res)
	}
	var sc score
	get(t, srv, "/matches/match-1001/score", &sc)
	var c commentary
	get(t, srv, "/matches/match-1001/commentary", &c)
	if sc.summary() != "4/0 in 0.1 (live)" || c.text("b1") != "four" {
		t.Fatalf("state changed: %s, b1=%q", sc.summary(), c.text("b1"))
	}
}

func TestCommentaryEqualOrLowerRevisionKeepsText(t *testing.T) {
	srv := newServer(t, "provider-a")
	steps := []struct {
		body    []byte
		applied bool
	}{
		{event("d1", "", ball("b1", 1, 2, "corrected first")), true},
		{event("d2", "", ball("b1", 1, 1, "older revision")), false},
		{event("d3", "", ball("b1", 1, 2, "same revision")), false},
	}
	for i, s := range steps {
		if code, res := push(t, srv, s.body); code != http.StatusOK || res.CommentaryApplied != s.applied {
			t.Fatalf("step %d: got %d %+v, want applied=%v", i+1, code, res, s.applied)
		}
	}
	var c commentary
	get(t, srv, "/matches/match-1001/commentary", &c)
	if c.ids() != "b1:rev2" || c.text("b1") != "corrected first" || c.Items[0].OccurredAt != "2026-10-22T14:03:11.000Z" {
		t.Fatalf("got %+v, want b1 rev 2 with its text and the event time", c)
	}
}

func TestWebhookRejectsWithoutStoring(t *testing.T) {
	srv := newServer(t, "provider-a")
	valid := string(event("d1", snap(1, 1, 4), ball("b1", 1, 1, "four")))
	cases := []struct {
		name string
		body string
		want int
	}{
		{"malformed JSON", `{"provider":`, http.StatusBadRequest},
		{"missing deliveryId", strings.Replace(valid, `"deliveryId":"d1",`, "", 1), http.StatusBadRequest},
		{"wrong provider", strings.Replace(valid, `"provider":"provider-a"`, `"provider":"provider-b"`, 1), http.StatusBadRequest},
		{"neither snapshot nor commentary", string(event("d1", "", "")), http.StatusBadRequest},
		{"unknown status", strings.Replace(valid, `"live"`, `"paused"`, 1), http.StatusBadRequest},
		{"snapshot revision 0", strings.Replace(valid, `"revision":1,"status"`, `"revision":0,"status"`, 1), http.StatusBadRequest},
		{"missing runs", strings.Replace(valid, `"runs":4,`, "", 1), http.StatusBadRequest},
		{"fractional runs", strings.Replace(valid, `"runs":4`, `"runs":4.5`, 1), http.StatusBadRequest},
		{"missing ballId", strings.Replace(valid, `"ballId":"b1",`, "", 1), http.StatusBadRequest},
		{"commentary revision 0", strings.Replace(valid, `"revision":1,"innings"`, `"revision":0,"innings"`, 1), http.StatusBadRequest},
		{"unknown match", strings.Replace(valid, "a-match-1001", "a-match-9999", 1), http.StatusUnprocessableEntity},
	}
	for _, c := range cases {
		if code, _ := push(t, srv, []byte(c.body)); code != c.want {
			t.Errorf("%s: got %d, want %d", c.name, code, c.want)
		}
	}
	var sc score
	get(t, srv, "/matches/match-1001/score", &sc)
	var c commentary
	get(t, srv, "/matches/match-1001/commentary", &c)
	if sc.Source != nil || len(c.Items) != 0 {
		t.Fatalf("rejected messages were stored: %+v %+v", sc, c)
	}
	if code, res := push(t, srv, []byte(valid)); code != http.StatusOK || res.Duplicate {
		t.Fatalf("d1 after rejections: got %d %+v, want 200 not duplicate (a rejected delivery must not be recorded)", code, res)
	}
}

func TestReadsBeforeAnyDataAndForUnknownMatch(t *testing.T) {
	srv := newServer(t, "provider-a")
	var sc score
	if code := get(t, srv, "/matches/match-1001/score", &sc); code != http.StatusOK || sc.summary() != "none (scheduled)" || sc.Source != nil {
		t.Fatalf("score: got %d %+v, want 200 scheduled with a null score", code, sc)
	}
	var c commentary
	if code := get(t, srv, "/matches/match-1001/commentary", &c); code != http.StatusOK || c.Items == nil || len(c.Items) != 0 {
		t.Fatalf("commentary: got %d %+v, want 200 with an empty list", code, c)
	}
	for _, path := range []string{"/matches/match-9999/score", "/matches/match-9999/commentary"} {
		var e map[string]string
		if code := get(t, srv, path, &e); code != http.StatusNotFound || e["error"] != "match not found" {
			t.Errorf("%s: got %d %v, want 404 match not found", path, code, e)
		}
	}
}

func TestScoreCarriesProviderTime(t *testing.T) {
	srv := newServer(t, "provider-a")
	push(t, srv, event("d1", snap(1, 1, 4), ""))
	var sc score
	get(t, srv, "/matches/match-1001/score", &sc)
	if sc.Source == nil || *sc.Source != "provider-a" || sc.AsOf == nil || *sc.AsOf != "2026-10-22T14:03:11.000Z" {
		t.Fatalf("got %+v, want source provider-a and asOf from occurredAt", sc)
	}
}

func str(p *string) string {
	if p == nil {
		return "null"
	}
	return *p
}

type summaryResp struct {
	ID     string  `json:"id"`
	Status string  `json:"status"`
	Source *string `json:"source"`
	Score  *struct {
		Runs    int64  `json:"runs"`
		Wickets int64  `json:"wickets"`
		Overs   string `json:"overs"`
	} `json:"score"`
}

func (m summaryResp) String() string {
	sc := "null"
	if m.Score != nil {
		sc = fmt.Sprintf("%d/%d in %s", m.Score.Runs, m.Score.Wickets, m.Score.Overs)
	}
	return fmt.Sprintf("%s %s source=%s score=%s", m.ID, m.Status, str(m.Source), sc)
}

func TestMatchListAndSummary(t *testing.T) {
	srv := newServer(t, "provider-a")
	var list struct{ Matches []summaryResp }
	if code := get(t, srv, "/matches", &list); code != http.StatusOK || len(list.Matches) != 1 ||
		list.Matches[0].String() != "match-1001 scheduled source=null score=null" {
		t.Fatalf("before data: got %d %v", code, list.Matches)
	}
	push(t, srv, event("d1", snap(1, 1, 4), ball("b1", 1, 1, "four")))
	get(t, srv, "/matches", &list)
	var one summaryResp
	code := get(t, srv, "/matches/match-1001", &one)
	want := "match-1001 live source=provider-a score=4/0 in 0.1"
	if list.Matches[0].String() != want || code != http.StatusOK || one.String() != want {
		t.Fatalf("got list %v and summary %d %v, want %s", list.Matches, code, one, want)
	}
	var e map[string]string
	if code := get(t, srv, "/matches/match-9999", &e); code != http.StatusNotFound {
		t.Fatalf("unknown match: got %d, want 404", code)
	}
}

func TestPrecedenceFallsBackAndOverrideIsHonoured(t *testing.T) {
	srv := newServer(t, "provider-b")
	push(t, srv, event("d1", snap(1, 1, 4), ball("b1", 1, 1, "four")))

	var sc score
	var c commentary
	get(t, srv, "/matches/match-1001/score", &sc)
	get(t, srv, "/matches/match-1001/commentary", &c)
	if sc.Source == nil || *sc.Source != "provider-a" || c.Source == nil || *c.Source != "provider-a" || c.ids() != "b1" {
		t.Fatalf("primary provider-b has no data, so provider-a should serve both: score from %s, commentary from %s [%s]", str(sc.Source), str(c.Source), c.ids())
	}

	sc, c = score{}, commentary{}
	get(t, srv, "/matches/match-1001/score?provider=provider-b", &sc)
	get(t, srv, "/matches/match-1001/commentary?provider=provider-b", &c)
	if sc.Source == nil || *sc.Source != "provider-b" || sc.summary() != "none (scheduled)" || len(c.Items) != 0 {
		t.Fatalf("override to provider-b: got %s from %s and [%s], want provider-b with no data", sc.summary(), str(sc.Source), c.ids())
	}

	var one summaryResp
	get(t, srv, "/matches/match-1001?provider=provider-a", &one)
	if one.String() != "match-1001 live source=provider-a score=4/0 in 0.1" {
		t.Fatalf("override on summary: got %v", one)
	}

	var e map[string]string
	if code := get(t, srv, "/matches/match-1001/score?provider=provider-z", &e); code != http.StatusBadRequest {
		t.Fatalf("unknown provider override: got %d, want 400", code)
	}
}
