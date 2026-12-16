package poller_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/soumik43/match-aggregator/internal/mock"
	"github.com/soumik43/match-aggregator/internal/poller"
	"github.com/soumik43/match-aggregator/internal/server"
	"github.com/soumik43/match-aggregator/internal/store"
)

type env struct {
	agg http.Handler
	p   *poller.Poller
}

// setup wires a real store and aggregator handler to a poller pointed at providerB.
func setup(t *testing.T, primary string, providerB http.Handler) env {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"))
	if err != nil {
		t.Fatal(err)
	}
	b := httptest.NewServer(providerB)
	t.Cleanup(func() {
		b.Close()
		st.Close()
	})
	return env{agg: server.New(st, primary), p: poller.New(st, b.URL, t.Logf)}
}

func (e env) do(method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	e.agg.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

// view renders what a client sees: "source score asOf [sequence:revision ...]".
func (e env) view(query string) string {
	var sc struct {
		Source        *string
		Runs, Wickets *int
		Overs, AsOf   *string
	}
	json.Unmarshal(e.do("GET", "/matches/match-1001/score"+query, "").Body.Bytes(), &sc)
	var c struct {
		Items []struct{ Sequence, Revision int }
	}
	json.Unmarshal(e.do("GET", "/matches/match-1001/commentary"+query, "").Body.Bytes(), &c)
	if sc.Source == nil {
		return "nothing"
	}
	out := *sc.Source + " "
	if sc.Runs != nil {
		out += fmt.Sprintf("%d/%d in %s @%s", *sc.Runs, *sc.Wickets, *sc.Overs, (*sc.AsOf)[11:19])
	} else {
		out += "no score"
	}
	var balls []string
	for _, it := range c.Items {
		b := fmt.Sprint(it.Sequence)
		if it.Revision > 1 {
			b += fmt.Sprintf(":rev%d", it.Revision)
		}
		balls = append(balls, b)
	}
	return out + " [" + strings.Join(balls, " ") + "]"
}

func TestPollScenario(t *testing.T) {
	b := mock.NewPollServer(t.Logf)
	e := setup(t, "provider-a", b)
	want := []struct {
		err  string
		view string
	}{
		{"", "provider-b 98/2 in 12.4 @14:03:11 [76 77]"},
		{"", "provider-b 98/2 in 12.4 @14:03:11 [76 77]"},
		{"", "provider-b 102/2 in 12.5 @14:03:40 [76 77 78]"},
		{"", "provider-b 102/2 in 12.5 @14:03:40 [76 77 78]"},
		{"HTTP 503", "provider-b 102/2 in 12.5 @14:03:40 [76 77 78]"},
		{"", "provider-b 106/2 in 12.6 @14:04:10 [76 77:rev2 78 79]"},
	}
	steps := mock.PollScenario()
	if len(steps) != len(want) {
		t.Fatalf("poll scenario has %d steps, test expects %d", len(steps), len(want))
	}
	for i, step := range steps {
		b.SetStep(i)
		// Every step is polled twice: a repeated identical poll must change nothing.
		for poll := 1; poll <= 2; poll++ {
			err := e.p.PollOnce(context.Background())
			if (err == nil) != (want[i].err == "") || (err != nil && !strings.Contains(err.Error(), want[i].err)) {
				t.Fatalf("step %d %s, poll %d: error %v, want %q", i, step.Name, poll, err, want[i].err)
			}
			if got := e.view(""); got != want[i].view {
				t.Fatalf("step %d %s, poll %d:\n got %s\nwant %s", i, step.Name, poll, got, want[i].view)
			}
		}
	}
}

const pushA = `{"provider":"provider-a","deliveryId":"d1","occurredAt":"2026-10-22T14:00:00.000Z","providerMatchId":"a-match-1001",
	"snapshot":{"sequence":1,"revision":1,"status":"live","innings":1,"runs":4,"wickets":0,"overs":"0.4"},
	"commentary":{"ballId":"b1","sequence":1,"revision":1,"innings":1,"over":0,"ball":4,"text":"four"}}`

func TestPrimaryServesWheneverItHasData(t *testing.T) {
	e := setup(t, "provider-a", mock.NewPollServer(t.Logf))
	e.p.PollOnce(context.Background())
	if got := e.view(""); got != "provider-b 98/2 in 12.4 @14:03:11 [76 77]" {
		t.Fatalf("only B has data: got %s", got)
	}
	if rec := e.do("POST", "/webhooks/provider-a", pushA); rec.Code != http.StatusOK {
		t.Fatalf("push: %d %s", rec.Code, rec.Body)
	}
	if got := e.view(""); got != "provider-a 4/0 in 0.4 @14:00:00 [1]" {
		t.Fatalf("both have data, primary A: got %s", got)
	}
	if got := e.view("?provider=provider-b"); got != "provider-b 98/2 in 12.4 @14:03:11 [76 77]" {
		t.Fatalf("override to B: got %s", got)
	}

	e = setup(t, "provider-b", mock.NewPollServer(t.Logf))
	e.do("POST", "/webhooks/provider-a", pushA)
	e.p.PollOnce(context.Background())
	if got := e.view(""); got != "provider-b 98/2 in 12.4 @14:03:11 [76 77]" {
		t.Fatalf("both have data, primary B: got %s", got)
	}
}

// fakeB answers each path with a fixed status and body.
type fakeB map[string]struct {
	status int
	body   string
}

func (f fakeB) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	resp, ok := f[r.URL.Path]
	if !ok {
		resp.status = http.StatusNotFound
	}
	w.WriteHeader(resp.status)
	w.Write([]byte(resp.body))
}

const (
	scorePath = "/provider/matches/b-match-1001/score"
	commPath  = "/provider/matches/b-match-1001/commentary"
	goodScore = `{"provider":"provider-b","providerMatchId":"b-match-1001",
		"snapshot":{"sequence":15,"revision":1,"status":"live","innings":1,"runs":98,"wickets":2,"overs":"12.4","asOf":"2026-10-22T14:03:11.000Z"}}`
	goodBall = `{"ballId":"inn1-12.4","sequence":77,"revision":1,"innings":1,"over":12,"ball":4,"text":"four"}`
)

func TestPollFailuresWriteNothingAndStayIndependent(t *testing.T) {
	cases := []struct {
		name string
		b    fakeB
		err  string
		view string
	}{
		{
			name: "one invalid ball rejects the whole commentary list",
			b: fakeB{
				scorePath: {503, ""},
				commPath:  {200, `{"provider":"provider-b","providerMatchId":"b-match-1001","items":[` + goodBall + `,{"sequence":78,"revision":1,"innings":1,"over":12,"ball":5,"text":"no id"}]}`},
			},
			err:  "commentary.ballId is required",
			view: "nothing",
		},
		{
			name: "a response for another match is rejected",
			b: fakeB{
				scorePath: {200, strings.Replace(goodScore, `"providerMatchId":"b-match-1001"`, `"providerMatchId":"b-match-2002"`, 1)},
				commPath:  {503, ""},
			},
			err:  `asked for provider-b "b-match-1001"`,
			view: "nothing",
		},
		{
			name: "a commentary error does not hold back a newer score",
			b: fakeB{
				scorePath: {200, goodScore},
				commPath:  {503, ""},
			},
			err:  "commentary b-match-1001: HTTP 503",
			view: "provider-b 98/2 in 12.4 @14:03:11 []",
		},
		{
			name: "a score error does not hold back new balls",
			b: fakeB{
				scorePath: {500, ""},
				commPath:  {200, `{"provider":"provider-b","providerMatchId":"b-match-1001","items":[` + goodBall + `]}`},
			},
			err:  "score b-match-1001: HTTP 500",
			view: "provider-b no score [77]",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := setup(t, "provider-a", c.b)
			err := e.p.PollOnce(context.Background())
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Fatalf("error %v, want it to mention %q", err, c.err)
			}
			if got := e.view(""); got != c.view {
				t.Fatalf("got %s, want %s", got, c.view)
			}
		})
	}
}
