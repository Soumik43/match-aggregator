// Package poller polls Provider B and hands what it returns to the store.
package poller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/soumik43/match-aggregator/internal/store"
)

const providerB = "provider-b"

type Poller struct {
	store   *store.Store
	baseURL string
	client  *http.Client
	logf    func(string, ...any)
}

func New(st *store.Store, baseURL string, logf func(string, ...any)) *Poller {
	// The default client never times out, so one hung provider would stall polling for good.
	return &Poller{store: st, baseURL: baseURL, client: &http.Client{Timeout: 2 * time.Second}, logf: logf}
}

// Run polls once straight away and then every interval until ctx is cancelled.
func (p *Poller) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		if err := p.PollOnce(ctx); err != nil && ctx.Err() == nil {
			p.logf("poll: %s", strings.ReplaceAll(err.Error(), "\n", "; "))
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// PollOnce fetches score and commentary for every Provider B match; a failure in one never holds back the other.
func (p *Poller) PollOnce(ctx context.Context) error {
	ids, err := p.store.ProviderMatches(ctx, providerB)
	if err != nil {
		return err
	}
	var errs []error
	for _, id := range ids {
		errs = append(errs, p.pollScore(ctx, id), p.pollCommentary(ctx, id))
	}
	return errors.Join(errs...)
}

type envelope struct {
	Provider        string `json:"provider"`
	ProviderMatchID string `json:"providerMatchId"`
}

func (e envelope) check(id string) error {
	if e.Provider != providerB || e.ProviderMatchID != id {
		return fmt.Errorf("%w: response is for %s %q, asked for %s %q", store.ErrInvalid, e.Provider, e.ProviderMatchID, providerB, id)
	}
	return nil
}

func (p *Poller) pollScore(ctx context.Context, id string) error {
	var resp struct {
		envelope
		Snapshot *store.Snapshot `json:"snapshot"`
	}
	err := p.get(ctx, "/provider/matches/"+url.PathEscape(id)+"/score", &resp)
	if err == nil {
		err = resp.check(id)
	}
	if err == nil && resp.Snapshot == nil {
		err = fmt.Errorf("%w: snapshot is missing", store.ErrInvalid)
	}
	if err != nil {
		return fmt.Errorf("score %s: %w", id, err)
	}
	applied, err := p.store.ApplySnapshot(ctx, providerB, id, resp.Snapshot)
	if err != nil {
		return fmt.Errorf("score %s: %w", id, err)
	}
	if applied {
		p.logf("poll: score %s applied (%d, %d)", id, *resp.Snapshot.Sequence, *resp.Snapshot.Revision)
	}
	return nil
}

func (p *Poller) pollCommentary(ctx context.Context, id string) error {
	var resp struct {
		envelope
		Items []store.Ball `json:"items"`
	}
	err := p.get(ctx, "/provider/matches/"+url.PathEscape(id)+"/commentary", &resp)
	if err == nil {
		err = resp.check(id)
	}
	if err != nil {
		return fmt.Errorf("commentary %s: %w", id, err)
	}
	changed, err := p.store.ApplyCommentary(ctx, providerB, id, resp.Items)
	if err != nil {
		return fmt.Errorf("commentary %s: %w", id, err)
	}
	if changed > 0 {
		p.logf("poll: commentary %s, %d of %d balls new or corrected", id, changed, len(resp.Items))
	}
	return nil
}

func (p *Poller) get(ctx context.Context, path string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.baseURL+path, nil)
	if err != nil {
		return err
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(v)
}
