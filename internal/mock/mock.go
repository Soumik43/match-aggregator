// Package mock holds the deterministic provider scenarios shared by the mock binaries and the tests.
package mock

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

//go:embed push.json
var pushJSON []byte

// PushStep is one webhook delivery; Event is the exact body Provider A sends.
type PushStep struct {
	Name  string          `json:"name"`
	Event json.RawMessage `json:"event"`
}

func PushScenario() []PushStep {
	var steps []PushStep
	if err := json.Unmarshal(pushJSON, &steps); err != nil {
		panic("push.json: " + err.Error()) // embedded at build time, so this is a programming error
	}
	return steps
}

// SendPush posts every scenario step to url in order, one per interval. Like a real
// provider it resends the same body after a 5xx or a network error, and moves on after a 4xx.
func SendPush(ctx context.Context, url string, interval time.Duration, logf func(string, ...any)) error {
	client := &http.Client{Timeout: 5 * time.Second}
	for i, step := range PushScenario() {
		if i > 0 {
			if err := sleep(ctx, interval); err != nil {
				return err
			}
		}
		for attempt := 1; ; attempt++ {
			status, body, err := post(ctx, client, url, step.Event)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err == nil && status < 500 {
				logf("%d. %-42s %d %s", i+1, step.Name, status, body)
				break
			}
			if err == nil {
				err = fmt.Errorf("HTTP %d%s", status, strings.TrimRight(" "+body, " "))
			}
			logf("%d. %-42s attempt %d failed (%v), resending", i+1, step.Name, attempt, err)
			if err := sleep(ctx, interval); err != nil {
				return err
			}
		}
	}
	return nil
}

func post(ctx context.Context, client *http.Client, url string, body []byte) (int, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, string(bytes.TrimSpace(b)), err
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
