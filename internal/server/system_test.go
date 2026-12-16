package server_test

import (
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/soumik43/match-aggregator/internal/mock"
	"github.com/soumik43/match-aggregator/internal/poller"
	"github.com/soumik43/match-aggregator/internal/server"
	"github.com/soumik43/match-aggregator/internal/store"
)

// readAll returns every client read, for both providers, as one string to compare.
func readAll(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	var out strings.Builder
	for _, path := range []string{
		"/matches",
		"/matches/match-1001",
		"/matches/match-1001/score",
		"/matches/match-1001/commentary",
		"/matches/match-1001/score?provider=provider-b",
		"/matches/match-1001/commentary?provider=provider-b",
	} {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		fmt.Fprintf(&out, "%s %d %s", path, resp.StatusCode, body)
	}
	return out.String()
}

func TestRestartAgainstTheSameDatabaseKeepsEverything(t *testing.T) {
	path := filepath.Join(t.TempDir(), "aggregator.db")
	b := mock.NewPollServer(t.Logf)
	providerB := httptest.NewServer(b)
	defer providerB.Close()

	st, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(server.New(st, "provider-a"))
	for _, step := range mock.PushScenario() {
		push(t, srv, step.Event)
	}
	b.SetStep(len(mock.PollScenario()) - 1)
	if err := poller.New(st, providerB.URL, t.Logf).PollOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := readAll(t, srv)
	srv.Close()
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	srv = httptest.NewServer(server.New(st, "provider-a"))
	defer srv.Close()

	if after := readAll(t, srv); after != before {
		t.Fatalf("reads changed across the restart:\nbefore %s\n after %s", before, after)
	}
	for _, want := range []string{`"status":"innings_break"`, `"runs":11`, `"out, review stays out"`, `"runs":106`, `"revision":2`} {
		if !strings.Contains(before, want) {
			t.Fatalf("reads before the restart lack %s, so the comparison proves nothing: %s", want, before)
		}
	}
	if _, res := push(t, srv, mock.PushScenario()[1].Event); !res.Duplicate {
		t.Fatalf("replaying d2 after the restart: %+v, want duplicate (processed deliveries must survive)", res)
	}
}

func TestConcurrentWritesStillFollowTheRules(t *testing.T) {
	srv := newServer(t, "provider-a")
	const n = 50
	start := make(chan struct{})
	var wg sync.WaitGroup
	var fresh atomic.Int32
	send := func(body []byte, countFresh bool) {
		<-start
		code, res, err := post(srv, body)
		if err != nil || code != http.StatusOK {
			t.Errorf("POST: %d %v", code, err)
			return
		}
		if countFresh && !res.Duplicate {
			fresh.Add(1)
		}
	}
	// Snapshot (k, 1) and revision k of ball b1 for every k, in a fixed shuffled order.
	for _, i := range rand.New(rand.NewPCG(1, 2)).Perm(n) {
		k := i + 1
		body := event(fmt.Sprintf("s%d", k), snap(k, 1, k), ball("b1", 1, k, fmt.Sprintf("rev %d", k)))
		wg.Go(func() { send(body, false) })
	}
	// One delivery id sent 20 times at once: exactly one of them may be processed.
	dup := event("dup", "", ball("b2", 2, 1, "only once"))
	for range 20 {
		wg.Go(func() { send(dup, true) })
	}
	close(start)
	wg.Wait()

	var sc score
	get(t, srv, "/matches/match-1001/score", &sc)
	var c commentary
	get(t, srv, "/matches/match-1001/commentary", &c)
	if sc.summary() != "50/0 in 0.50 (live)" || c.ids() != "b1:rev50 b2" || c.text("b1") != "rev 50" {
		t.Fatalf("got %s [%s] b1=%q, want the newest of each: 50/0 in 0.50 [b1:rev50 b2] b1=\"rev 50\"", sc.summary(), c.ids(), c.text("b1"))
	}
	if fresh.Load() != 1 {
		t.Fatalf("%d of 20 concurrent copies of one delivery were processed, want exactly 1", fresh.Load())
	}
}
