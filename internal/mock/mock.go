// Package mock holds the deterministic provider scenarios shared by the mock binaries and the tests.
package mock

import (
	_ "embed"
	"encoding/json"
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
