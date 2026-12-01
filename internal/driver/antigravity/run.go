package antigravity

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"

	"github.com/Firmary/bridge/internal/driver"
	"github.com/Firmary/bridge/internal/driver/prompt"
	"github.com/Firmary/bridge/internal/launch"
	"github.com/Firmary/bridge/internal/protocol"
)

// askingMode is agy's default session mode, which asks (session/request_permission) before edits and commands, per
// the person's permission settings. Its Auto mode reads files outside the workspace, edits files in git repositories
// outside it and runs commands it judges safe without asking, so permissionAnswer would never see them.
const askingMode = "default"

// MaxOutputTokensCap bounds the ticket's maxOutputTokens. agy has no setting that caps a turn's output, so the value
// is only checked, not enforced (as for Codex).
const MaxOutputTokensCap = 128000

// firmaryServer is the name Firmary's MCP server has in agy's session; agy names its tools mcp_firmary_<tool>.
const (
	firmaryServer = "firmary"
	firmaryTools  = "mcp_" + firmaryServer + "_"
)

// efforts maps each launch effort to the thinking levels agy may offer, best match first. agy 1.5.20 offers low,
// medium, high and xhigh; max runs as the highest it has.
var efforts = map[string][]string{
	"low": {"low"}, "medium": {"medium"}, "high": {"high"}, "xhigh": {"xhigh", "high"}, "max": {"max", "xhigh", "high"},
}

// systemPromptText is the turn's instructions: the launch profile's, else Firmary's built-in default for its tools.
// For agy they are appended to agy's own system prompt, never put in its place.
func systemPromptText(l launch.Profile) string {
	if l.SystemPrompt != "" {
		return l.SystemPrompt
	}
	return prompt.Fallback(l.HasTool(launch.ToolWebSearch), l.HasTool(launch.ToolFirmary))
}

// input is the person's turn, wrapped the same way as for Claude Code and Codex.
func input(t driver.Turn) string {
	return "<firmary_context>\n" + t.Context + "\n</firmary_context>\n\n" + t.Prompt
}

// mcpServers is session/new's mcpServers: Firmary's own MCP server when the turn turns the firmary tool on, else
// none. ACP's HTTP server form; the token goes to agy only in this message, on its standard input, never on a
// command line or in a file.
func mcpServers(f *launch.Firmary) []any {
	if f == nil {
		return []any{}
	}
	return []any{map[string]any{
		"type": "http", "name": firmaryServer, "url": f.URL,
		"headers": []any{map[string]any{"name": "Authorization", "value": "Bearer " + f.AccessToken}},
	}}
}

// permissionAnswer answers agy's session/request_permission as the person's client: Firmary's own MCP tools are
// allowed once when the turn turned them on (Firmary checks the person's access and approvals itself); anything else
// agy asks to do on this computer is declined once. agy keeps its tools and goes on with the turn either way.
func permissionAnswer(params json.RawMessage, firmary bool) any {
	var p struct {
		ToolCall struct {
			Name  string `json:"name"`
			Title string `json:"title"`
		} `json:"toolCall"`
		Options []struct {
			OptionID string `json:"optionId"`
			Kind     string `json:"kind"`
		} `json:"options"`
	}
	_ = json.Unmarshal(params, &p)
	want := "reject_once"
	if firmary && strings.HasPrefix(p.ToolCall.Name, firmaryTools) {
		want = "allow_once"
	}
	for _, o := range p.Options {
		if o.Kind == want {
			return map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": o.OptionID}}
		}
	}
	return map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}
}

// Run runs one turn with the person's agy in their profile, over ACP: one process, one session, one prompt.
func (d *Driver) Run(ctx context.Context, p driver.Profile, t driver.Turn, emit func(protocol.StreamEvent)) error {
	fail := func(class, pattern string) error {
		emit(protocol.Error(class, pattern))
		return &driver.Failure{Class: class, Pattern: pattern}
	}
	_, bin := d.Installed()
	if bin == "" {
		return fail(protocol.ClassFatal, "provider_not_installed")
	}
	if !ModelRe.MatchString(t.Model) {
		return fail(protocol.ClassPolicy, "model_invalid")
	}
	if t.MaxOutputTokens <= 0 || t.MaxOutputTokens > MaxOutputTokensCap {
		return fail(protocol.ClassPolicy, "max_output_tokens_invalid")
	}
	gen := d.generation(p)
	firmary := t.Launch.HasTool(launch.ToolFirmary)
	if firmary != (t.Firmary != nil) {
		return fail(protocol.ClassPolicy, string(launch.ReasonFirmaryInvalid))
	}
	if err := makeDirs(p); err != nil {
		return fail(protocol.ClassFatal, "profile_unavailable")
	}
	// The turn's own empty workspace, gone with the turn: whatever agy writes in it stays out of the next one.
	dir, err := os.MkdirTemp(workRoot(p), "turn-")
	if err != nil {
		return fail(protocol.ClassFatal, "profile_unavailable")
	}
	defer os.RemoveAll(dir)

	rctx, stop := context.WithCancel(ctx)
	defer stop()
	cmd := d.command(rctx, bin, p, dir, "acp")
	// stderr is kept in memory, bounded, only to classify a failure. It is never logged or forwarded.
	var stderr bytes.Buffer
	cmd.Stderr = &limitedWriter{w: &stderr, n: 64 << 10}
	c, err := startACP(cmd)
	if err != nil {
		return fail(protocol.ClassFatal, "spawn_failed")
	}
	defer c.close()

	// ended reports a turn that ended because ctx did, or agy stopped, as the right failure.
	ended := func(err error) error {
		switch {
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			return fail(protocol.ClassTransient, "turn_timeout")
		case ctx.Err() != nil:
			return fail(protocol.ClassFatal, "cancelled")
		}
		// agy's stderr is whole only once it has exited.
		c.close()
		said := stderr.String()
		class, pattern := Classify(said)
		if pattern == "unclassified" {
			class, pattern = protocol.ClassFatal, "no_result"
		}
		return d.failed(p, gen, emit, fail, class, pattern, said)
	}
	refused := func(e *rpcError) error {
		class, pattern := Classify(e.text())
		return d.failed(p, gen, emit, fail, class, pattern, e.text())
	}

	appendPrompt, err := d.initialize(rctx, c)
	if err != nil {
		return ended(err)
	}
	if !appendPrompt {
		// Without agy's own offer to append a system prompt, Firmary's instructions (a firm's locked ones among them)
		// would be dropped: the turn doesn't run.
		return fail(protocol.ClassPolicy, "prompt_extension_unsupported")
	}
	res, rerr, err := c.call(rctx, "session/new", map[string]any{
		"cwd":        dir,
		"mcpServers": mcpServers(t.Firmary),
		"_meta":      map[string]any{"antigravity": map[string]any{"systemPrompt": map[string]any{"append": systemPromptText(t.Launch)}}},
	})
	if err != nil {
		return ended(err)
	}
	if rerr != nil {
		return refused(rerr)
	}
	s, ok := parseSession(res)
	if !ok {
		return fail(protocol.ClassFatal, "no_result")
	}
	// The turn runs only in the mode that asks first; a session that can't be put in it doesn't run.
	if s.mode != askingMode {
		if !s.modes[askingMode] {
			return fail(protocol.ClassPolicy, "permission_mode_unavailable")
		}
		_, rerr, err := c.call(rctx, "session/set_mode", map[string]any{"sessionId": s.ID, "modeId": askingMode})
		if err != nil {
			return ended(err)
		}
		if rerr != nil {
			return fail(protocol.ClassPolicy, "permission_mode_unavailable")
		}
	}

	// The model the ticket names, as agy's session offers it: its model option, else its listed ids.
	switch {
	case s.modelOption.offers(t.Model):
		_, rerr, err = c.call(rctx, "session/set_config_option", map[string]any{"sessionId": s.ID, "configId": s.modelOption.ID, "value": t.Model})
	case s.available[t.Model]:
		_, rerr, err = c.call(rctx, "session/set_model", map[string]any{"sessionId": s.ID, "modelId": t.Model})
	default:
		return fail(protocol.ClassPolicy, "model_not_available")
	}
	if err != nil {
		return ended(err)
	}
	if rerr != nil {
		return refused(rerr)
	}
	for _, level := range efforts[t.Launch.Effort] {
		if s.effortOption.offers(level) {
			if _, rerr, err = c.call(rctx, "session/set_config_option", map[string]any{"sessionId": s.ID, "configId": s.effortOption.ID, "value": level}); err != nil {
				return ended(err)
			}
			if rerr != nil {
				return refused(rerr)
			}
			break
		}
	}

	emit(protocol.Start(t.Model))
	c.update = func(params json.RawMessage) {
		var u struct {
			SessionID string `json:"sessionId"`
			Update    struct {
				Kind    string `json:"sessionUpdate"`
				Content struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"update"`
		}
		if json.Unmarshal(params, &u) != nil || u.SessionID != s.ID {
			return
		}
		if u.Update.Kind == "agent_message_chunk" && u.Update.Content.Type == "text" && u.Update.Content.Text != "" {
			emit(protocol.TextDelta(u.Update.Content.Text))
		}
	}
	c.permission = func(params json.RawMessage) any { return permissionAnswer(params, firmary) }
	res, rerr, err = c.call(rctx, "session/prompt", map[string]any{
		"sessionId": s.ID,
		"prompt":    []any{map[string]any{"type": "text", "text": input(t)}},
	})
	if err != nil {
		return ended(err)
	}
	if rerr != nil {
		return refused(rerr)
	}
	var end struct {
		StopReason string `json:"stopReason"`
		Usage      *struct {
			InputTokens       int64 `json:"inputTokens"`
			OutputTokens      int64 `json:"outputTokens"`
			CachedReadTokens  int64 `json:"cachedReadTokens"`
			CachedWriteTokens int64 `json:"cachedWriteTokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(res, &end) != nil {
		return fail(protocol.ClassFatal, "no_result")
	}
	switch end.StopReason {
	case "end_turn", "":
	case "cancelled":
		return fail(protocol.ClassFatal, "cancelled")
	case "refusal":
		return fail(protocol.ClassPolicy, "refused")
	case "max_tokens":
		return fail(protocol.ClassFatal, "output_limit")
	default:
		return fail(protocol.ClassFatal, "no_result")
	}
	var tok *protocol.TokenCounts
	if u := end.Usage; u != nil {
		tok = &protocol.TokenCounts{Input: u.InputTokens, Output: u.OutputTokens, CacheRead: u.CachedReadTokens, CacheWrite: u.CachedWriteTokens}
	}
	// The plan agy reports with each session keeps the status fresh at no cost.
	if version, _ := d.Installed(); version != "" {
		d.remember(p, gen, version, driver.ProviderStatus{Installed: version, SignedIn: true, AccountType: s.Tier, Models: s.Models,
			AccountEmail: recordedAccount(p)})
	}
	emit(protocol.Done(s.ID, tok))
	return nil
}

// failed reports a refused turn; said is agy's text for it, read only for when the quota resets. A suspension is kept
// as the profile's status for StatusTTL, so nothing asks Google about it again sooner (T8); another sign-in or plan
// problem drops the cached status, so the next status asks agy rather than repeating a stale "signed in". A usage
// limit says so with a limit event carrying the reset time agy gave; nothing is retried here (terms checklist T11):
// Firmary waits until then.
func (d *Driver) failed(p driver.Profile, gen uint64, emit func(protocol.StreamEvent), fail func(class, pattern string) error, class, pattern, said string) error {
	switch version, _ := d.Installed(); {
	case pattern == "account_suspended":
		d.rememberFailure(p, gen, version, &driver.Failure{Class: class, Pattern: pattern})
	case class == protocol.ClassAuth || class == protocol.ClassRateLimit:
		d.forget(p)
	}
	if pattern == "usage_limit" {
		emit(protocol.Limit(resetsAt(said, d.now())))
	}
	return fail(class, pattern)
}
