package mock

import (
	"bytes"
	_ "embed"
	"encoding/json"
	"net/http"
	"sync"
)

//go:embed poll.json
var pollJSON []byte

// PollMatchID is the only match the Provider B mock knows.
const PollMatchID = "b-match-1001"

// PollStep is what Provider B answers on each endpoint while this step is current.
type PollStep struct {
	Name       string   `json:"name"`
	Score      Response `json:"score"`
	Commentary Response `json:"commentary"`
}

type Response struct {
	Status int             `json:"status"`
	Body   json.RawMessage `json:"body"`
}

func PollScenario() []PollStep {
	var steps []PollStep
	if err := json.Unmarshal(pollJSON, &steps); err != nil {
		panic("poll.json: " + err.Error()) // embedded at build time, so this is a programming error
	}
	for i := range steps {
		steps[i].Score.Body = compact(steps[i].Score.Body)
		steps[i].Commentary.Body = compact(steps[i].Commentary.Body)
	}
	return steps
}

// compact drops the fixture file's indentation, so responses look like a real provider's.
func compact(body json.RawMessage) json.RawMessage {
	var b bytes.Buffer
	if json.Compact(&b, body) != nil {
		return body
	}
	return b.Bytes()
}

// PollServer serves Provider B's endpoints from the current step, which only moves when told to.
type PollServer struct {
	http.Handler
	steps []PollStep
	logf  func(string, ...any)

	mu   sync.Mutex
	step int
}

func NewPollServer(logf func(string, ...any)) *PollServer {
	p := &PollServer{steps: PollScenario(), logf: logf}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /provider/matches/{id}/score", func(w http.ResponseWriter, r *http.Request) {
		p.serve(w, r, func(s PollStep) Response { return s.Score })
	})
	mux.HandleFunc("GET /provider/matches/{id}/commentary", func(w http.ResponseWriter, r *http.Request) {
		p.serve(w, r, func(s PollStep) Response { return s.Commentary })
	})
	mux.HandleFunc("GET /provider/control", func(w http.ResponseWriter, r *http.Request) {
		p.writeStep(w, p.Step())
	})
	mux.HandleFunc("POST /provider/control/next", func(w http.ResponseWriter, r *http.Request) {
		n, _ := p.Next()
		p.writeStep(w, n)
	})
	p.Handler = mux
	p.logf("step 0: %s", p.steps[0].Name)
	return p
}

func (p *PollServer) Step() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.step
}

func (p *PollServer) SetStep(n int) {
	p.mu.Lock()
	p.step = n
	p.mu.Unlock()
	p.logf("step %d: %s", n, p.steps[n].Name)
}

// Next advances one step and reports whether it moved; the last step stays current.
func (p *PollServer) Next() (int, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.step == len(p.steps)-1 {
		return p.step, false
	}
	p.step++
	p.logf("step %d: %s", p.step, p.steps[p.step].Name)
	return p.step, true
}

func (p *PollServer) serve(w http.ResponseWriter, r *http.Request, pick func(PollStep) Response) {
	w.Header().Set("Content-Type", "application/json")
	if r.PathValue("id") != PollMatchID {
		w.WriteHeader(http.StatusNotFound)
		w.Write([]byte(`{"error":"match not found"}`))
		return
	}
	resp := pick(p.steps[p.Step()])
	w.WriteHeader(resp.Status)
	if len(resp.Body) == 0 {
		resp.Body = []byte(`{"error":"temporarily unavailable"}`)
	}
	w.Write(resp.Body)
}

func (p *PollServer) writeStep(w http.ResponseWriter, n int) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"step": n, "name": p.steps[n].Name, "lastStep": len(p.steps) - 1})
}
