package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/Firmary/bridge/internal/helper"
)

// Firmary's kill switch for each adapter is a PostHog feature flag, kill.bridge.<adapter> (firmary-os ADR 0081,
// step 7). PostHog allows no dot in a key, so the flag is kill__bridge__<adapter>. Turned on for everyone (rollout
// 100%), it puts that adapter in the manifest's disabledAdapters, and a Link that reads the manifest refuses the
// adapter's turns. The Link itself never calls PostHog: the switch reaches it signed, inside the manifest.

// flagsURL is PostHog's flag-evaluation endpoint for Firmary's US project.
var flagsURL = "https://us.i.posthog.com/flags?v=2"

// killSwitchAdapters are the adapters that have a kill switch, in manifest order.
var killSwitchAdapters = []string{helper.AdapterClaudeCode, helper.AdapterCodex}

func killSwitchFlag(adapter string) string { return "kill__bridge__" + adapter }

// postHogToken is Firmary's PostHog project token (phc_…): public by design, it can capture events and evaluate
// flags but read nothing. Empty means the kill switches aren't read.
func postHogToken() string { return strings.TrimSpace(os.Getenv("POSTHOG_PROJECT_TOKEN")) }

// disabledAdapters asks PostHog which adapters' kill switches are on. Any doubt is an error, never an answer: a flag
// PostHog didn't return or couldn't compute must not quietly turn an adapter back on, or off.
func disabledAdapters(token string) ([]string, error) {
	keys := make([]string, len(killSwitchAdapters))
	for i, a := range killSwitchAdapters {
		keys[i] = killSwitchFlag(a)
	}
	body, _ := json.Marshal(map[string]any{
		"api_key": token, "distinct_id": "firmary-bridge-release", "flag_keys_to_evaluate": keys,
	})
	client := &http.Client{Timeout: 30 * time.Second}
	res, err := client.Post(flagsURL, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("PostHog kill switches: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("PostHog kill switches: HTTP %d", res.StatusCode)
	}
	var answer struct {
		Errors bool `json:"errorsWhileComputingFlags"`
		Flags  map[string]struct {
			Enabled bool `json:"enabled"`
		} `json:"flags"`
	}
	if err := json.NewDecoder(res.Body).Decode(&answer); err != nil {
		return nil, fmt.Errorf("PostHog kill switches: %w", err)
	}
	if answer.Errors {
		return nil, fmt.Errorf("PostHog kill switches: PostHog couldn't compute every flag")
	}
	disabled := []string{}
	for _, a := range killSwitchAdapters {
		flag, ok := answer.Flags[killSwitchFlag(a)]
		if !ok {
			return nil, fmt.Errorf("PostHog kill switches: no flag %s", killSwitchFlag(a))
		}
		if flag.Enabled {
			disabled = append(disabled, a)
		}
	}
	return disabled, nil
}
