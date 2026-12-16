// Package server exposes the Provider A webhook and the client read API.
package server

import (
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/soumik43/match-aggregator/internal/store"
)

const providerA = "provider-a"

// KnownProvider reports whether p names one of the configured providers.
func KnownProvider(p string) bool { return p == providerA || p == "provider-b" }

type server struct {
	store   *store.Store
	primary string
}

func New(st *store.Store, primary string) http.Handler {
	s := &server{store: st, primary: primary}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /webhooks/provider-a", s.pushA)
	mux.HandleFunc("GET /matches", s.matches)
	mux.HandleFunc("GET /matches/{id}", s.match)
	mux.HandleFunc("GET /matches/{id}/score", s.score)
	mux.HandleFunc("GET /matches/{id}/commentary", s.commentary)
	return mux
}

type pushEvent struct {
	Provider        string          `json:"provider"`
	DeliveryID      string          `json:"deliveryId"`
	OccurredAt      string          `json:"occurredAt"`
	ProviderMatchID string          `json:"providerMatchId"`
	Snapshot        *store.Snapshot `json:"snapshot"`
	Commentary      *store.Ball     `json:"commentary"`
}

func (s *server) pushA(w http.ResponseWriter, r *http.Request) {
	var ev pushEvent
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&ev); err != nil {
		writeError(w, http.StatusBadRequest, "malformed JSON: "+err.Error())
		return
	}
	switch {
	case ev.Provider != providerA:
		writeError(w, http.StatusBadRequest, `provider must be "provider-a"`)
		return
	case ev.DeliveryID == "":
		writeError(w, http.StatusBadRequest, "deliveryId is required")
		return
	case ev.ProviderMatchID == "":
		writeError(w, http.StatusBadRequest, "providerMatchId is required")
		return
	case ev.Snapshot == nil && ev.Commentary == nil:
		writeError(w, http.StatusBadRequest, "snapshot or commentary is required")
		return
	}
	// Provider A times the whole event, not each part.
	if ev.Snapshot != nil && ev.Snapshot.AsOf == "" {
		ev.Snapshot.AsOf = ev.OccurredAt
	}
	if ev.Commentary != nil && ev.Commentary.OccurredAt == "" {
		ev.Commentary.OccurredAt = ev.OccurredAt
	}
	res, err := s.store.ApplyPush(r.Context(), providerA, ev.DeliveryID, ev.ProviderMatchID, ev.Snapshot, ev.Commentary)
	switch {
	case errors.Is(err, store.ErrInvalid):
		writeError(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, store.ErrUnknownMatch):
		writeError(w, http.StatusUnprocessableEntity, err.Error())
	case err != nil:
		internalError(w, err)
	default:
		writeJSON(w, http.StatusOK, res)
	}
}

// matchSummary is the shape of one entry in GET /matches and of GET /matches/{id}.
type matchSummary struct {
	ID     string     `json:"id"`
	Status string     `json:"status"`
	Source *string    `json:"source"`
	Score  *scoreLine `json:"score"`
}

type scoreLine struct {
	Innings    int64   `json:"innings"`
	Runs       int64   `json:"runs"`
	Wickets    int64   `json:"wickets"`
	Overs      string  `json:"overs"`
	AsOf       *string `json:"asOf"`
	ReceivedAt *string `json:"receivedAt"`
}

func summary(sc store.Score) matchSummary {
	m := matchSummary{ID: sc.MatchID, Status: sc.Status, Source: sc.Source}
	if sc.Runs != nil {
		m.Score = &scoreLine{*sc.Innings, *sc.Runs, *sc.Wickets, *sc.Overs, sc.AsOf, sc.ReceivedAt}
	}
	return m
}

func (s *server) matches(w http.ResponseWriter, r *http.Request) {
	ids, err := s.store.Matches(r.Context())
	if err != nil {
		internalError(w, err)
		return
	}
	list := []matchSummary{}
	// ponytail: one read per match; fold into a single query if the match list grows.
	for _, id := range ids {
		sc, err := s.store.Score(r.Context(), id, store.Source{Primary: s.primary})
		if err != nil {
			internalError(w, err)
			return
		}
		list = append(list, summary(sc))
	}
	writeJSON(w, http.StatusOK, map[string]any{"matches": list})
}

func (s *server) match(w http.ResponseWriter, r *http.Request) {
	if src, ok := s.source(w, r); ok {
		sc, err := s.store.Score(r.Context(), r.PathValue("id"), src)
		respond(w, summary(sc), err)
	}
}

func (s *server) score(w http.ResponseWriter, r *http.Request) {
	if src, ok := s.source(w, r); ok {
		sc, err := s.store.Score(r.Context(), r.PathValue("id"), src)
		respond(w, sc, err)
	}
}

func (s *server) commentary(w http.ResponseWriter, r *http.Request) {
	if src, ok := s.source(w, r); ok {
		c, err := s.store.Commentary(r.Context(), r.PathValue("id"), src)
		respond(w, c, err)
	}
}

// source reads the optional ?provider= override; it writes a 400 and returns false for an unknown provider.
func (s *server) source(w http.ResponseWriter, r *http.Request) (store.Source, bool) {
	p := r.URL.Query().Get("provider")
	if p != "" && !KnownProvider(p) {
		writeError(w, http.StatusBadRequest, `provider must be "provider-a" or "provider-b"`)
		return store.Source{}, false
	}
	return store.Source{Primary: s.primary, Override: p}, true
}

func respond(w http.ResponseWriter, v any, err error) {
	switch {
	case errors.Is(err, store.ErrUnknownMatch):
		writeError(w, http.StatusNotFound, "match not found")
	case err != nil:
		internalError(w, err)
	default:
		writeJSON(w, http.StatusOK, v)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func internalError(w http.ResponseWriter, err error) {
	log.Printf("internal error: %v", err)
	writeError(w, http.StatusInternalServerError, "internal error")
}
