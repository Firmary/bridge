package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Firmary/bridge/internal/helper"
)

// Firmary's kill switch for each adapter is a PostHog feature flag, kill.bridge.<adapter> (firmary-os ADR 0081,
// step 7). PostHog allows no dot in a key, so the flag is kill__bridge__<adapter>. Turned on for everyone (rollout
// 100%), it puts that adapter in the manifest's disabledAdapters, and a Link that reads the manifest refuses the
// adapter's turns. The Link itself never calls PostHog: the switch reaches it signed, inside the manifest.

// flagsURL is PostHog's local-evaluation endpoint for Firmary's US project: every flag's definition.
var flagsURL = "https://us.i.posthog.com/api/feature_flag/local_evaluation"

// killSwitchAdapters are the adapters that have a kill switch, in manifest order.
var killSwitchAdapters = []string{helper.AdapterClaudeCode, helper.AdapterCodex, helper.AdapterAntigravity}

func killSwitchFlag(adapter string) string { return "kill__bridge__" + adapter }

// postHogKey is the project's flags secure key (POSTHOG_FLAGS_SECRET_KEY): it reads flag definitions and nothing
// else. Empty means the kill switches aren't read.
func postHogKey() string { return strings.TrimSpace(os.Getenv("POSTHOG_FLAGS_SECRET_KEY")) }

// postHogFlag is the part of a PostHog flag definition a kill switch needs.
type postHogFlag struct {
	Key     string `json:"key"`
	Active  bool   `json:"active"`
	Deleted bool   `json:"deleted"`
	Filters struct {
		Groups []postHogCondition `json:"groups"`
	} `json:"filters"`
}

type postHogCondition struct {
	Properties []json.RawMessage `json:"properties"`
	Rollout    *float64          `json:"rollout_percentage"`
}

// on: active, with a condition with no properties at 100% (the rule for every deployment-wide Firmary flag).
func (f postHogFlag) on() bool {
	return f.Active && !f.Deleted && slices.ContainsFunc(f.Filters.Groups, func(c postHogCondition) bool {
		return len(c.Properties) == 0 && (c.Rollout == nil || *c.Rollout == 100)
	})
}

// disabledAdapters asks PostHog which adapters' kill switches are on. Any doubt is an error, never an answer: a flag
// PostHog didn't return must not quietly turn an adapter back on, or off.
func disabledAdapters(key string) ([]string, error) {
	req, err := http.NewRequest(http.MethodGet, flagsURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	client := &http.Client{Timeout: 30 * time.Second}
	res, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("PostHog kill switches: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("PostHog kill switches: HTTP %d", res.StatusCode)
	}
	var answer struct {
		Flags []postHogFlag `json:"flags"`
	}
	if err := json.NewDecoder(res.Body).Decode(&answer); err != nil {
		return nil, fmt.Errorf("PostHog kill switches: %w", err)
	}
	disabled := []string{}
	for _, a := range killSwitchAdapters {
		i := slices.IndexFunc(answer.Flags, func(f postHogFlag) bool { return f.Key == killSwitchFlag(a) })
		if i < 0 {
			return nil, fmt.Errorf("PostHog kill switches: no flag %s", killSwitchFlag(a))
		}
		if answer.Flags[i].on() {
			disabled = append(disabled, a)
		}
	}
	return disabled, nil
}
