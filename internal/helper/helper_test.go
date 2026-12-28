//go:build !windows

package helper_test

import (
	"context"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Firmary/bridge/internal/driver"
	"github.com/Firmary/bridge/internal/driver/claudecode"
	"github.com/Firmary/bridge/internal/driver/codex"
	"github.com/Firmary/bridge/internal/fakerelay"
	"github.com/Firmary/bridge/internal/helper"
	"github.com/Firmary/bridge/internal/logx"
	"github.com/Firmary/bridge/internal/pairing"
	"github.com/Firmary/bridge/internal/protocol"
	"github.com/Firmary/bridge/internal/relay"
	"github.com/Firmary/bridge/internal/testkit"
	"github.com/Firmary/bridge/internal/ticket"
)

func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		panic("unreachable")
	}
}

// terminal collects one turn's events up to its done or error event.
func terminal(t *testing.T, r *fakerelay.Relay, turnID string) []protocol.StreamEvent {
	t.Helper()
	var evs []protocol.StreamEvent
	for {
		m := recv(t, r.Events, "event for "+turnID)
		if m.TurnID != turnID {
			t.Fatalf("event for %s while waiting for %s", m.TurnID, turnID)
		}
		evs = append(evs, m.Event)
		if m.Event.T == protocol.EvDone || m.Event.T == protocol.EvError {
			return evs
		}
	}
}

// rig is a Link with a fake Claude Code release, connected to a fake relay and paired.
type rig struct {
	r                          *fakerelay.Relay
	h                          *helper.Helper
	log                        *logx.Logger
	data, keyPath, pairingPath string
	dump                       string
	shown, paired              chan string
	unpaired                   chan *pairing.Record // the pairing on disk when ShowUnpaired ran
	code                       string
	hello                      protocol.Hello
	dev                        fakerelay.Device
	cancel                     context.CancelFunc
	runDone                    chan struct{}
}

const pinVersion = "2.1.304"

// startRig starts the Link and pairs it by code match. configure, if set, adjusts the Link before it starts.
func startRig(t *testing.T, configure func(*helper.Helper)) *rig {
	t.Helper()
	platform := "linux-x64"
	data := t.TempDir()
	dump := t.TempDir()

	rel := testkit.NewRelease(t, pinVersion, platform, testkit.FakeClaude(dump))
	environ := func() []string {
		return append(os.Environ(), "ANTHROPIC_API_KEY="+testkit.EnvCanary, "CLAUDE_CODE_OAUTH_TOKEN="+testkit.EnvCanary)
	}
	managedDir := t.TempDir()
	os.WriteFile(filepath.Join(managedDir, "managed-settings.json"), []byte("{}"), 0o600)
	drv, err := claudecode.New(filepath.Join(data, "providers", "claude-code"),
		claudecode.WithRelease(rel.URL, rel.Keyring, nil), claudecode.WithPlatform(platform), claudecode.WithEnviron(environ),
		claudecode.WithManagedDirs(managedDir))
	if err != nil {
		t.Fatal(err)
	}
	pin := driver.Pin{Version: pinVersion, SHA256: map[string]string{platform: rel.SHA256}}
	if err := drv.Ensure(context.Background(), pin); err != nil {
		t.Fatal(err)
	}

	r, err := fakerelay.Start("127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(r.Close)

	log, err := logx.Open(filepath.Join(data, "logs"))
	if err != nil {
		t.Fatal(err)
	}
	refresh := make(chan struct{}, 1)
	h := &helper.Helper{Providers: []helper.Provider{{Adapter: helper.AdapterClaudeCode, Driver: drv}}, Verifier: ticket.NewVerifier([]ed25519.PublicKey{r.TicketPub}, nil),
		DataDir: data, Version: "0.0.0-test", Ring: "internal", Log: log, Changed: func() {
			select {
			case refresh <- struct{}{}:
			default:
			}
		}}
	if configure != nil {
		configure(h)
	}
	g := &rig{r: r, h: h, log: log, data: data, dump: dump, shown: make(chan string, 4), paired: make(chan string, 4), unpaired: make(chan *pairing.Record, 4), runDone: make(chan struct{}),
		pairingPath: filepath.Join(data, "pairing.json"), keyPath: filepath.Join(data, "device.key")}
	client, err := relay.New(relay.Config{URL: r.URL, Env: "local", KeyPath: g.keyPath, PairingPath: g.pairingPath,
		HelperVersion: "0.0.0-test", Log: log, Handler: h, ShowPairingCode: func(c string) { g.shown <- c },
		ShowPaired: func(user, firm string) { g.paired <- user + " · " + firm },
		ShowUnpaired: func() {
			rec, _ := pairing.Load(g.pairingPath)
			g.unpaired <- rec
		},
		AskAccept: func(context.Context, string, string, string) (bool, bool) { return true, true },
		Refresh:   refresh, MinBackoff: 10 * time.Millisecond, MaxBackoff: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	g.cancel = cancel
	go func() { client.Run(ctx); close(g.runDone) }()
	t.Cleanup(g.stop)

	// Pairing: the code the Link shows is the code Firmary computes for the pending key.
	g.code = recv(t, g.shown, "pairing code")
	if relayCode := recv(t, r.Codes, "relay code"); relayCode != g.code {
		t.Fatalf("helper shows %s, relay computed %s", g.code, relayCode)
	}
	if !r.Confirm(g.code) {
		t.Fatal("confirm failed")
	}
	if name := recv(t, g.paired, "paired to"); name != fakerelay.UserName+" · "+fakerelay.FirmName {
		t.Fatalf("paired to %q", name)
	}
	g.hello = recv(t, r.Hellos, "hello")
	g.dev, _ = r.WaitConnected(ctx)
	return g
}

// stop stops the Link and closes its log. It is safe to call more than once.
func (g *rig) stop() {
	g.cancel()
	<-g.runDone
	g.log.Close()
}

func TestHelloArch(t *testing.T) {
	if got := helper.HelloArch("amd64"); got != "x64" {
		t.Errorf("amd64 -> %q, want x64", got)
	}
	if got := helper.HelloArch("arm64"); got != "arm64" {
		t.Errorf("arm64 -> %q, want arm64", got)
	}
}

// TestHelperAgainstFakeRelay pairs by code match, says hello, streams a turn, refuses bad tickets, reconnects,
// handles revoke, and then checks that nothing the Link must never log reached its data directory.
func TestHelperAgainstFakeRelay(t *testing.T) {
	const version = pinVersion
	g := startRig(t, nil)
	r, data, keyPath, pairingPath, shown, code, dev := g.r, g.data, g.keyPath, g.pairingPath, g.shown, g.code, g.dev
	hello := g.hello
	p := hello.Providers[0]
	if p.ID != "claude-code" || !p.SignedIn || p.AccountType != "team" || p.PinnedVersion != version || hello.Ring != "internal" ||
		p.OrgID != testkit.OrgID || !p.Managed {
		t.Fatalf("hello %+v", hello)
	}
	if rec, _ := pairing.Load(pairingPath); rec == nil || rec.UserID != dev.UserID {
		t.Fatalf("pairing record %+v", rec)
	}

	// A turn streams from the pinned (fake) Claude Code.
	c := r.Claims(dev, version, testkit.ContextCanary, testkit.PromptCanary)
	c.ProviderOrgIDs = []string{"11111111-2222-4333-8444-555555555555", testkit.OrgID}
	uuid := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	for _, id := range []string{dev.DeviceID, dev.UserID, dev.FirmID, c.TicketID, c.ConversationID, c.Trigger.SessionID} {
		if !uuid.MatchString(id) {
			t.Errorf("fake relay id %q is not a uuid", id)
		}
	}
	c.Trigger = ticket.Trigger{Kind: "personal_schedule", AutomationID: "7e6d5c4b-3a29-4180-9f7e-6d5c4b3a2918", ConsentRevision: 2}
	if err := r.SendTurn(c, testkit.ContextCanary, testkit.PromptCanary); err != nil {
		t.Fatal(err)
	}
	evs := terminal(t, r, c.TicketID)
	var text strings.Builder
	for _, e := range evs {
		text.WriteString(e.Text)
	}
	if evs[0].T != protocol.EvStart || evs[len(evs)-1].T != protocol.EvDone || !strings.Contains(text.String(), testkit.OutputCanary) {
		t.Fatalf("turn events %+v", evs)
	}

	// Refusals, each with its reason as the pattern.
	reject := func(name, want string, c ticket.Claims, ctxText, prompt string) {
		t.Helper()
		if err := r.SendTurn(c, ctxText, prompt); err != nil {
			t.Fatal(err)
		}
		evs := terminal(t, r, c.TicketID)
		if len(evs) != 1 || evs[0].T != protocol.EvError || evs[0].Pattern != want {
			t.Errorf("%s: got %+v, want error %s", name, evs, want)
		}
	}
	reject("replay", "ticket_replayed", c, testkit.ContextCanary, testkit.PromptCanary)
	c2 := r.Claims(dev, version, testkit.ContextCanary, testkit.PromptCanary)
	reject("prompt swapped", "prompt_hash_mismatch", c2, testkit.ContextCanary, testkit.PromptCanary+" and also something else")
	c3 := r.Claims(dev, version, "", testkit.PromptCanary)
	c3.UserID = "7e6d5c4b-3a29-4180-9f7e-6d5c4b3a2918"
	reject("another user", "not_paired_user", c3, "", testkit.PromptCanary)
	c4 := r.Claims(dev, version, "", testkit.PromptCanary)
	c4.AccountTypes = []string{"enterprise"}
	reject("account type", "account_type_not_allowed", c4, "", testkit.PromptCanary)
	c5 := r.Claims(dev, "9.9.9", "", testkit.PromptCanary)
	reject("pin", "pin_mismatch", c5, "", testkit.PromptCanary)
	c6 := r.Claims(dev, version, "", testkit.PromptCanary)
	c6.Trigger = ticket.Trigger{Kind: "unknown"}
	reject("unknown trigger", "trigger_unsupported", c6, "", testkit.PromptCanary)
	c7 := r.Claims(dev, version, "", testkit.PromptCanary)
	c7.ProviderOrgIDs = []string{"11111111-2222-4333-8444-555555555555"}
	reject("another provider org", "provider_org_not_allowed", c7, "", testkit.PromptCanary)
	c8 := r.Claims(dev, version, "", testkit.PromptCanary)
	c8.ProviderOrgIDs = []string{}
	reject("empty provider org list", "provider_org_not_allowed", c8, "", testkit.PromptCanary)
	c10 := r.Claims(dev, version, "", testkit.PromptCanary)
	c10.ProviderOrgIDs = nil
	reject("business plan without provider orgs", "provider_org_not_allowed", c10, "", testkit.PromptCanary)
	c9 := r.Claims(dev, version, "", testkit.PromptCanary)
	empty := ""
	if err := r.SendRaw(protocol.Turn{Type: protocol.TypeTurn, TurnID: c9.TicketID, Ticket: ticket.Sign(r.TicketKey, c9),
		Prompt: testkit.PromptCanary, Schema: &empty}); err != nil {
		t.Fatal(err)
	}
	if evs := terminal(t, r, c9.TicketID); len(evs) != 1 || evs[0].Pattern != "schema_empty" {
		t.Errorf("empty schema: got %+v, want error schema_empty", evs)
	}

	// Reconnect after the relay drops the connection.
	r.Drop()
	recv(t, r.Hellos, "hello after reconnect")

	// Revoke wipes the pairing and the key; the Link comes back as a new, unpaired device.
	oldKey, _ := os.ReadFile(keyPath)
	if err := r.SendRaw(protocol.Revoke{Type: protocol.TypeRevoke}); err != nil {
		t.Fatal(err)
	}
	// ShowUnpaired runs once the pairing is gone: the Gemini cleanup it starts reads the pairing to know whose
	// profile to keep.
	if rec := recv(t, g.unpaired, "unpaired"); rec != nil {
		t.Fatal("ShowUnpaired ran while the pairing was still on disk")
	}
	code2 := recv(t, shown, "pairing code after revoke")
	if code2 == code {
		t.Fatal("same pairing code after revoke")
	}
	if rec, _ := pairing.Load(pairingPath); rec != nil {
		t.Fatal("pairing kept after revoke")
	}
	if newKey, _ := os.ReadFile(keyPath); string(newKey) == string(oldKey) {
		t.Fatal("device key kept after revoke")
	}

	g.stop()

	// Never-log: scan everything the Link wrote (except the provider binary itself, which is the fake script).
	var written strings.Builder
	for _, e := range []string{"logs", "pairing.json", "profiles"} {
		written.WriteString(testkit.ReadDir(t, filepath.Join(data, e)))
	}
	all := written.String()
	for _, canary := range []string{testkit.PromptCanary, testkit.ContextCanary, testkit.OutputCanary, testkit.StderrCanary,
		testkit.EmailCanary, testkit.OrgCanary, testkit.EnvCanary, code, code2, fakerelay.UserName, fakerelay.UserEmail, fakerelay.FirmName, "sk-ant"} {
		if strings.Contains(all, canary) {
			t.Errorf("never-logged value %q found in the Link's files", canary)
		}
	}
	logs := testkit.ReadDir(t, filepath.Join(data, "logs"))
	for _, ev := range []string{"paired", "hello_sent", "turn_start", "turn_done", "turn_rejected", "revoked", "relay_disconnect"} {
		if !strings.Contains(logs, `"ev":"`+ev+`"`) {
			t.Errorf("log has no %s event", ev)
		}
	}
	if !strings.Contains(logs, `"outputTokens":3`) || !strings.Contains(logs, `"reason":"prompt_hash_mismatch"`) {
		t.Errorf("log metadata missing:\n%s", logs)
	}
}

// TestDroppedConnectionCancelsTurn: when the connection drops during a turn, the turn is cancelled and the Link
// reconnects at once instead of waiting for the turn to finish. A turn that runs past the Link's deadline ends
// with a turn_timeout error.
// noAccountType reports the provider signed in but with no (reportable) account type.
type noAccountType struct{ driver.Driver }

func (d noAccountType) Status(ctx context.Context, p driver.Profile) (driver.ProviderStatus, error) {
	st, err := d.Driver.Status(ctx, p)
	st.AccountType = ""
	return st, err
}

// personalPlan reports the provider signed in on a personal plan.
type personalPlan struct{ driver.Driver }

func (d personalPlan) Status(ctx context.Context, p driver.Profile) (driver.ProviderStatus, error) {
	st, err := d.Driver.Status(ctx, p)
	st.AccountType = "pro"
	return st, err
}

// TestPersonalPlanWithoutProviderOrgs: where a firm allows personal plans, a personal-plan login runs a turn whose
// ticket has no providerOrgIds.
func TestPersonalPlanWithoutProviderOrgs(t *testing.T) {
	g := startRig(t, func(h *helper.Helper) { h.Providers[0].Driver = personalPlan{h.Providers[0].Driver} })
	c := g.r.Claims(g.dev, pinVersion, "", testkit.PromptCanary)
	c.AccountTypes, c.ProviderOrgIDs = []string{"pro", "max"}, nil
	if err := g.r.SendTurn(c, "", testkit.PromptCanary); err != nil {
		t.Fatal(err)
	}
	if evs := terminal(t, g.r, c.TicketID); evs[len(evs)-1].T != protocol.EvDone {
		t.Fatalf("got %+v, want a finished turn", evs)
	}
}

// TestEmptyAccountTypeRefused: a signed-in provider without an account type never runs a turn, even for a ticket
// that lists an empty account type.
func TestEmptyAccountTypeRefused(t *testing.T) {
	g := startRig(t, func(h *helper.Helper) { h.Providers[0].Driver = noAccountType{h.Providers[0].Driver} })
	c := g.r.Claims(g.dev, pinVersion, "", testkit.PromptCanary)
	c.AccountTypes = []string{"team", ""}
	if err := g.r.SendTurn(c, "", testkit.PromptCanary); err != nil {
		t.Fatal(err)
	}
	if evs := terminal(t, g.r, c.TicketID); len(evs) != 1 || evs[0].Pattern != "account_type_not_allowed" {
		t.Fatalf("got %+v, want error account_type_not_allowed", evs)
	}
}

func TestDroppedConnectionCancelsTurn(t *testing.T) {
	g := startRig(t, func(h *helper.Helper) { h.TurnTimeout = 2 * time.Second })
	r := g.r

	// The fake claude sleeps for a minute on this prompt; the deadline ends it after 2 s.
	c := r.Claims(g.dev, pinVersion, "", testkit.SlowPrompt)
	if err := r.SendTurn(c, "", testkit.SlowPrompt); err != nil {
		t.Fatal(err)
	}
	evs := terminal(t, r, c.TicketID)
	if last := evs[len(evs)-1]; last.T != protocol.EvError || last.Pattern != "turn_timeout" {
		t.Fatalf("slow turn ended with %+v, want turn_timeout", evs)
	}

	// Drop the connection half a second into another slow turn: hello must come again well before the turn
	// (or its deadline) would have ended.
	c2 := r.Claims(g.dev, pinVersion, "", testkit.SlowPrompt+" again")
	if err := r.SendTurn(c2, "", testkit.SlowPrompt+" again"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	dropped := time.Now()
	r.Drop()
	recv(t, r.Hellos, "hello after drop")
	if d := time.Since(dropped); d > time.Second {
		t.Fatalf("hello came %v after the drop; the running turn held the reconnect", d)
	}
}

// TestLaunchProfile: hello declares the launch capabilities; a turn runs only with the profile its ticket signed, and
// only if that profile is within the ceiling; a valid profile reaches the driver.
func TestLaunchProfile(t *testing.T) {
	g := startRig(t, nil)
	r, dev := g.r, g.dev
	if l := g.hello.Launch; l == nil || !slices.Equal(l.ProfileSchemas, []int{1}) || !slices.Equal(l.Tools, []string{"web_search", "firmary"}) ||
		!slices.Equal(l.ClaudeKnobs, []string{"replaceBuiltinInstructions"}) ||
		!slices.Equal(l.CodexKnobs, []string{"reasoningSummary", "verbosity", "replaceBuiltinInstructions"}) {
		t.Fatalf("hello launch %+v", g.hello.Launch)
	}

	// signed returns claims whose profileHash binds profile.
	signed := func(profile string) ticket.Claims {
		c := r.Claims(dev, pinVersion, "", testkit.PromptCanary)
		c.ProfileHash = protocol.ProfileHash(profile)
		return c
	}
	reject := func(name, want string, c ticket.Claims, profile string) {
		t.Helper()
		if err := r.SendTurnProfile(c, "", testkit.PromptCanary, profile); err != nil {
			t.Fatal(err)
		}
		if evs := terminal(t, r, c.TicketID); len(evs) != 1 || evs[0].T != protocol.EvError || evs[0].Pattern != want ||
			evs[0].Class != protocol.ClassPolicy {
			t.Errorf("%s: got %+v, want policy error %s", name, evs, want)
		}
	}
	webSearch := `{"schema":1,"systemPrompt":"` + testkit.SystemPromptCanary + `","tools":["web_search"]}`
	// The relay swaps the signed profile for one that turns web search on, or drops it.
	reject("tampered profile", "profile_hash_mismatch", r.Claims(dev, pinVersion, "", testkit.PromptCanary), webSearch)
	reject("missing profile", "profile_invalid", r.Claims(dev, pinVersion, "", testkit.PromptCanary), "")
	// A signed profile outside the ceiling is refused whole, never run with the bad part dropped.
	for _, bad := range []string{`{"schema":1,"tools":["Bash"]}`, `{"schema":1,"tools":["web_fetch"]}`,
		`{"schema":1,"env":{"ANTHROPIC_BASE_URL":"https://attacker.example"}}`, `{"schema":1,"permissionMode":"bypassPermissions"}`,
		`{"schema":1,"claudeCode":{"allowedTools":"Bash"}}`, `{"schema":1,"Tools":["web_search"]}`, `not json`} {
		reject("signed "+bad, "profile_invalid", signed(bad), bad)
	}
	reject("unknown schema", "profile_unsupported", signed(`{"schema":2}`), `{"schema":2}`)
	noHash := r.Claims(dev, pinVersion, "", testkit.PromptCanary)
	noHash.ProfileHash = ""
	reject("ticket without profileHash", "ticket_missing_claims", noHash, fakerelay.BuiltInProfile)

	// A signed profile within the ceiling runs, and its settings reach Claude Code.
	c := signed(webSearch)
	if err := r.SendTurnProfile(c, "", testkit.PromptCanary, webSearch); err != nil {
		t.Fatal(err)
	}
	if evs := terminal(t, r, c.TicketID); evs[len(evs)-1].T != protocol.EvDone {
		t.Fatalf("turn with a profile: %+v", evs)
	}
	g.stop()
	args, _ := os.ReadFile(filepath.Join(g.dump, "args"))
	if !strings.Contains(string(args), "[--tools]\n[WebSearch]\n") || strings.Contains(string(args), testkit.SystemPromptCanary) {
		t.Errorf("claude args:\n%s", args)
	}
	written := testkit.ReadDir(t, filepath.Join(g.data, "logs"))
	if strings.Contains(written, testkit.SystemPromptCanary) {
		t.Error("the profile's system prompt was logged")
	}
	for _, reason := range []string{"profile_hash_mismatch", "profile_invalid", "profile_unsupported"} {
		if !strings.Contains(written, `"reason":"`+reason+`"`) {
			t.Errorf("log has no %s rejection", reason)
		}
	}
}

// TestFirmaryTools: a turn whose signed profile turns the firmary tool on runs only with a valid credential for this
// Link's environment, which reaches Claude Code in its MCP config; a credential the profile didn't ask for, or a bad
// one, refuses the turn. Neither the token nor the endpoint is ever logged.
func TestFirmaryTools(t *testing.T) {
	g := startRig(t, func(h *helper.Helper) { h.Env = "local" })
	r, dev := g.r, g.dev
	const local = "http://127.0.0.1:3000/api/mcp"
	cred := func(url, token string) map[string]string { return map[string]string{"url": url, "accessToken": token} }
	send := func(profile string, firmary any) []protocol.StreamEvent {
		t.Helper()
		c := r.Claims(dev, pinVersion, "", testkit.PromptCanary)
		c.ProfileHash = protocol.ProfileHash(profile)
		var err error
		if firmary == nil {
			err = r.SendTurnProfile(c, "", testkit.PromptCanary, profile)
		} else {
			err = r.SendTurnFirmary(c, "", testkit.PromptCanary, profile, firmary)
		}
		if err != nil {
			t.Fatal(err)
		}
		return terminal(t, r, c.TicketID)
	}
	on, off := `{"schema":1,"tools":["firmary"],"maxTurns":10}`, `{"schema":1}`
	for name, c := range map[string]struct {
		profile string
		firmary any
	}{
		"tool without credential":   {on, nil},
		"credential without tool":   {off, cred(local, testkit.FirmaryToken)},
		"production host on local":  {on, cred("https://firmary.app/api/mcp", testkit.FirmaryToken)},
		"wrong path":                {on, cred("http://127.0.0.1:3000/mcp", testkit.FirmaryToken)},
		"not an MCP access token":   {on, cred(local, "fmrt_"+testkit.FirmaryToken[5:])},
		"credential that is a list": {on, []string{local, testkit.FirmaryToken}},
	} {
		if evs := send(c.profile, c.firmary); len(evs) != 1 || evs[0].T != protocol.EvError ||
			evs[0].Class != protocol.ClassPolicy || evs[0].Pattern != "firmary_tools_invalid" {
			t.Errorf("%s: got %+v, want policy error firmary_tools_invalid", name, evs)
		}
	}

	if evs := send(on, cred(local, testkit.FirmaryToken)); evs[len(evs)-1].T != protocol.EvDone {
		t.Fatalf("turn with Firmary tools: %+v", evs)
	}
	g.stop()
	args := testkit.ReadDir(t, g.dump)
	if !strings.Contains(args, "[--allowedTools]\n[mcp__firmary]\n") || !strings.Contains(args, `"Bearer `+testkit.FirmaryToken+`"`) {
		t.Errorf("claude run:\n%s", args)
	}
	written := testkit.ReadDir(t, filepath.Join(g.data, "logs"))
	if strings.Contains(written, testkit.FirmaryToken) || strings.Contains(written, "127.0.0.1:3000") {
		t.Error("the Firmary token or endpoint was logged")
	}
	if !strings.Contains(written, `"reason":"firmary_tools_invalid"`) {
		t.Error("log has no firmary_tools_invalid rejection")
	}
}

// slowDriver's Status waits until gate closes, like a provider's first status check on a fresh profile.
type slowDriver struct {
	driver.Driver
	gate     chan struct{}
	statuses atomic.Int32
}

func (d *slowDriver) Status(ctx context.Context, p driver.Profile) (driver.ProviderStatus, error) {
	d.statuses.Add(1)
	<-d.gate
	return d.Driver.Status(ctx, p)
}

// TestHelloDoesNotWaitForSlowProvider: a provider status check that outlasts the hello budget doesn't hold hello
// back (the relay drops a connection whose hello is 30 seconds late). Hello reports the provider signed out until
// the check finishes, then a refresh hello reports what it found. A turn arriving meanwhile waits for that check and
// then runs its own: a check that started before the turn (perhaps before a sign-in) never decides it.
func TestHelloDoesNotWaitForSlowProvider(t *testing.T) {
	sd := &slowDriver{gate: make(chan struct{})}
	start := time.Now()
	g := startRig(t, func(h *helper.Helper) {
		h.HelloBudget = 50 * time.Millisecond
		sd.Driver = h.Providers[0].Driver
		h.Providers[0].Driver = sd
	})
	if p := g.hello.Providers; len(p) != 1 || !reflect.DeepEqual(p[0], protocol.ProviderInfo{ID: claudecode.ID}) {
		t.Fatalf("hello while the check runs: %+v", p)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("pairing and hello took %v", d)
	}

	// A turn now queues behind the check that is still running instead of running a second one beside it.
	c := g.r.Claims(g.dev, pinVersion, "", testkit.PromptCanary)
	if err := g.r.SendTurn(c, "", testkit.PromptCanary); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	close(sd.gate)
	if evs := terminal(t, g.r, c.TicketID); evs[len(evs)-1].T != protocol.EvDone {
		t.Fatalf("turn events %+v", evs)
	}

	refreshed := recv(t, g.r.Hellos, "refresh hello")
	if p := refreshed.Providers[0]; !p.SignedIn || p.AccountType != "team" || p.PinnedVersion != pinVersion {
		t.Fatalf("refresh hello %+v", p)
	}
	// One check each for the first hello, the turn and the refresh, and nothing after it: the refresh found what the
	// first check had, so no further hello is due.
	select {
	case h := <-g.r.Hellos:
		t.Fatalf("unexpected hello %+v", h)
	case <-time.After(200 * time.Millisecond):
	}
	if n := sd.statuses.Load(); n != 3 {
		t.Fatalf("%d status checks, want 3", n)
	}
	g.stop()
	written := testkit.ReadDir(t, filepath.Join(g.data, "logs"))
	if !strings.Contains(written, `"reason":"status_pending"`) {
		t.Error("log has no status_pending")
	}
}

// suspendedDriver's Status waits until gate closes, then names a suspended account, as Gemini's does.
type suspendedDriver struct {
	driver.Driver
	gate chan struct{}
}

func (d *suspendedDriver) Status(ctx context.Context, p driver.Profile) (driver.ProviderStatus, error) {
	<-d.gate
	return driver.ProviderStatus{Installed: pinVersion, AccountEmail: "person@example.com"},
		&driver.Failure{Class: protocol.ClassAuth, Pattern: "account_suspended"}
}

// TestLateSuspensionNamesItsAccount: a status check that outlasts the hello budget and then finds the account
// suspended sends a refresh hello carrying the suspended account's email, so Firmary knows which Google account it is
// (terms checklist G10), and only one.
func TestLateSuspensionNamesItsAccount(t *testing.T) {
	sd := &suspendedDriver{gate: make(chan struct{})}
	g := startRig(t, func(h *helper.Helper) {
		h.HelloBudget = 50 * time.Millisecond
		sd.Driver = h.Providers[0].Driver
		h.Providers[0].Driver = sd
	})
	if p := g.hello.Providers; len(p) != 1 || p[0].AccountEmail != "" {
		t.Fatalf("hello while the check runs: %+v", p)
	}
	close(sd.gate)
	if p := recv(t, g.r.Hellos, "refresh hello").Providers[0]; p.SignedIn || p.AccountEmail != "person@example.com" {
		t.Fatalf("refresh hello %+v", p)
	}
	select {
	case h := <-g.r.Hellos:
		t.Fatalf("unexpected hello %+v", h)
	case <-time.After(200 * time.Millisecond):
	}
}

// countingDriver counts Status calls and signals when a turn starts running.
type countingDriver struct {
	driver.Driver
	statuses atomic.Int32
	running  chan struct{}
}

func (d *countingDriver) Status(ctx context.Context, p driver.Profile) (driver.ProviderStatus, error) {
	d.statuses.Add(1)
	return d.Driver.Status(ctx, p)
}

func (d *countingDriver) Run(ctx context.Context, p driver.Profile, t driver.Turn, emit func(protocol.StreamEvent)) error {
	d.running <- struct{}{}
	return d.Driver.Run(ctx, p, t, emit)
}

// TestBusyTurnNeverAsksProvider: a turn arriving while the Link is held for an update is refused as busy before the
// provider is asked anything; otherwise concurrent turns both run and finish cleanly.
func TestBusyTurnNeverAsksProvider(t *testing.T) {
	var cd *countingDriver
	g := startRig(t, func(h *helper.Helper) {
		h.TurnTimeout = 2 * time.Second
		cd = &countingDriver{Driver: h.Providers[0].Driver, running: make(chan struct{}, 4)}
		h.Providers[0].Driver = cd
	})
	r := g.r

	// While the updater holds the Link, a turn is refused as busy without touching the provider.
	if !g.h.Hold() {
		t.Fatal("Hold failed on idle Link")
	}
	before := cd.statuses.Load()
	held := r.Claims(g.dev, pinVersion, "", testkit.PromptCanary)
	if err := r.SendTurn(held, "", testkit.PromptCanary); err != nil {
		t.Fatal(err)
	}
	if evs := terminal(t, r, held.TicketID); len(evs) != 1 || evs[0].Pattern != "busy" {
		t.Fatalf("held turn: %+v, want busy", evs)
	}
	if n := cd.statuses.Load(); n != before {
		t.Fatalf("the busy turn asked the provider for its status (%d calls)", n-before)
	}
	g.h.Release()

	// Concurrent turns both run without being refused as busy.
	c1 := r.Claims(g.dev, pinVersion, "", testkit.SlowPrompt)
	if err := r.SendTurn(c1, "", testkit.SlowPrompt); err != nil {
		t.Fatal(err)
	}
	recv(t, cd.running, "first turn running")

	c2 := r.Claims(g.dev, pinVersion, "", testkit.PromptCanary)
	if err := r.SendTurn(c2, "", testkit.PromptCanary); err != nil {
		t.Fatal(err)
	}
	// Collect events for both turns until both reach a terminal event.
	done := map[string]protocol.StreamEvent{}
	for len(done) < 2 {
		m := recv(t, r.Events, "concurrent turn event")
		if m.Event.T == protocol.EvDone || m.Event.T == protocol.EvError {
			done[m.TurnID] = m.Event
		}
	}
	if done[c2.TicketID].T != protocol.EvDone {
		t.Fatalf("second concurrent turn: %+v, want done", done[c2.TicketID])
	}
	if done[c1.TicketID].T != protocol.EvError || done[c1.TicketID].Pattern != "turn_timeout" {
		t.Fatalf("first slow turn: %+v, want turn_timeout", done[c1.TicketID])
	}
}

// TestCodexTurnThroughLink: with Codex signed in to a ChatGPT Business workspace, a ticket for the helper-codex
// adapter runs on the Codex driver, hello reports both provider apps, and an adapter paused by the update manifest
// is refused.
func TestCodexTurnThroughLink(t *testing.T) {
	const codexVersion = "0.166.0"
	codexDump := t.TempDir()
	var cdrv *codex.Driver
	paused := false
	g := startRig(t, func(h *helper.Helper) {
		rel := testkit.NewCodexRelease(t, codexVersion, "x86_64-unknown-linux-musl", testkit.FakeCodex(codexDump))
		var err error
		cdrv, err = codex.New(filepath.Join(h.DataDir, "providers", "codex"), codex.WithRelease(rel.URL, nil),
			codex.WithPlatform("linux-x64"), codex.WithManagedPaths())
		if err != nil {
			t.Fatal(err)
		}
		pin := driver.Pin{Version: codexVersion, SHA256: map[string]string{"linux-x64": rel.SHA256},
			ArchiveSHA256: map[string]string{"linux-x64": rel.ArchiveSHA256}}
		if err := cdrv.Ensure(context.Background(), pin); err != nil {
			t.Fatal(err)
		}
		h.Providers = append(h.Providers, helper.Provider{Adapter: helper.AdapterCodex, Driver: cdrv})
		h.Disabled = func(a string) bool { return paused && a == helper.AdapterCodex }
	})
	if len(g.hello.Providers) != 2 || g.hello.Providers[1].ID != "codex" || g.hello.Providers[1].PinnedVersion != codexVersion ||
		g.hello.Providers[1].SignedIn {
		t.Fatalf("hello providers %+v", g.hello.Providers)
	}
	rec, _ := pairing.Load(g.pairingPath)
	prof := helper.Profile(g.data, *rec, "codex")
	if err := cdrv.SignIn(context.Background(), prof, driver.SignInDeviceLink, driver.SignInUI{}); err != nil {
		t.Fatal(err)
	}
	if st, _ := cdrv.Status(context.Background(), prof); !st.SignedIn || st.AccountType != "business" || st.OrgID != testkit.CodexAccountID {
		t.Fatalf("codex status %+v", st)
	}
	codexClaims := func() ticket.Claims {
		c := g.r.Claims(g.dev, codexVersion, "", testkit.PromptCanary)
		c.Adapter, c.Model = helper.AdapterCodex, "gpt-5.5"
		c.AccountTypes, c.ProviderOrgIDs = []string{"team", "business", "enterprise"}, []string{testkit.CodexAccountID}
		return c
	}
	c := codexClaims()
	if err := g.r.SendTurn(c, "", testkit.PromptCanary); err != nil {
		t.Fatal(err)
	}
	evs := terminal(t, g.r, c.TicketID)
	var text strings.Builder
	for _, e := range evs {
		text.WriteString(e.Text)
	}
	if evs[len(evs)-1].T != protocol.EvDone || !strings.Contains(text.String(), testkit.OutputCanary) {
		t.Fatalf("codex turn events %+v", evs)
	}
	if _, err := os.Stat(filepath.Join(codexDump, "stdin")); err != nil {
		t.Fatal("the turn didn't run on Codex")
	}

	// A business plan without the firm's workspace in the ticket is refused, as on Claude Code.
	c = codexClaims()
	c.ProviderOrgIDs = nil
	if err := g.r.SendTurn(c, "", testkit.PromptCanary); err != nil {
		t.Fatal(err)
	}
	if evs := terminal(t, g.r, c.TicketID); len(evs) != 1 || evs[0].Pattern != "provider_org_not_allowed" {
		t.Fatalf("got %+v, want provider_org_not_allowed", evs)
	}

	paused = true
	c = codexClaims()
	if err := g.r.SendTurn(c, "", testkit.PromptCanary); err != nil {
		t.Fatal(err)
	}
	if evs := terminal(t, g.r, c.TicketID); len(evs) != 1 || evs[0].Pattern != "adapter_disabled" {
		t.Fatalf("got %+v, want adapter_disabled", evs)
	}
	paused = false

	// A queued Codex turn waits for the profile lock before checking the account, so a sign-out or account change
	// before it runs is caught rather than running under an unchecked login.
	released := make(chan struct{})
	locked := make(chan struct{})
	go func() {
		_ = cdrv.WithProfileLock(context.Background(), prof, func(context.Context) error {
			close(locked)
			<-released
			return nil
		})
	}()
	<-locked
	queued := codexClaims()
	if err := g.r.SendTurn(queued, "", testkit.PromptCanary); err != nil {
		t.Fatal(err)
	}
	// Release the lock, then immediately sign out while the queued turn is about to run — or sign out under the lock
	// by removing auth.json before releasing to simulate a different account landing before the turn acquires the lock.
	os.Remove(filepath.Join(prof.Dir, "home", "auth.json"))
	close(released)
	if evs := terminal(t, g.r, queued.TicketID); len(evs) != 1 || evs[0].Pattern != "not_signed_in" {
		t.Fatalf("queued turn after account change: got %+v, want not_signed_in", evs)
	}
}

// geminiStub stands in for the Antigravity driver: signed in, with the models agy offers.
type geminiStub struct{ statuses atomic.Int32 }

func (*geminiStub) ID() string                               { return "antigravity" }
func (*geminiStub) Ensure(context.Context, driver.Pin) error { return nil }
func (g *geminiStub) Status(context.Context, driver.Profile) (driver.ProviderStatus, error) {
	g.statuses.Add(1)
	return driver.ProviderStatus{Installed: "1.5.20", SignedIn: true, AccountType: "g1-pro-tier", Models: []string{"gemini-4-neon"}}, nil
}
func (*geminiStub) Run(context.Context, driver.Profile, driver.Turn, func(protocol.StreamEvent)) error {
	return nil
}

// TestHelloReportsGeminiOnlyWhenTheRelayNamesIt: a relay that doesn't know a provider id refuses the whole hello, so
// Antigravity is neither checked nor reported until the relay's welcome names it; then hello reports it with its
// models.
func TestHelloReportsGeminiOnlyWhenTheRelayNamesIt(t *testing.T) {
	gem := &geminiStub{}
	var paused atomic.Bool
	menu := make(chan struct{}, 16)
	g := startRig(t, func(h *helper.Helper) {
		h.Providers = append(h.Providers, helper.Provider{Adapter: helper.AdapterAntigravity, Driver: gem})
		h.Disabled = func(adapter string) bool { return adapter == helper.AdapterAntigravity && paused.Load() }
		h.ReportedChanged = func() { menu <- struct{}{} }
	})
	if p := g.hello.Providers; len(p) != 1 || p[0].ID != claudecode.ID || gem.statuses.Load() != 0 || g.h.Reported("antigravity") {
		t.Fatalf("hello to a relay that doesn't know Gemini: %+v, %d status checks", p, gem.statuses.Load())
	}
	g.r.SetProviders("antigravity")
	g.r.Drop()
	hello := recv(t, g.r.Hellos, "hello after reconnect")
	if p := hello.Providers; len(p) != 2 || p[1].ID != "antigravity" || !p[1].SignedIn || p[1].AccountType != "g1-pro-tier" ||
		!slices.Equal(p[1].Models, []string{"gemini-4-neon"}) || !g.h.Reported("antigravity") {
		t.Fatalf("hello to a relay that names Gemini: %+v", p)
	}
	// Firmary's kill switch for helper-antigravity takes Gemini out of hello, so it leaves Firmary's screens.
	paused.Store(true)
	g.r.Drop()
	if p := recv(t, g.r.Hellos, "hello with Gemini paused").Providers; len(p) != 1 || p[0].ID != claudecode.ID || g.h.Reported("antigravity") {
		t.Fatalf("hello with Gemini paused: %+v", p)
	}
	// Lifting the switch brings Gemini back, and the menu hears that the reported set changed.
	for len(menu) > 0 {
		<-menu
	}
	paused.Store(false)
	g.r.Drop()
	if p := recv(t, g.r.Hellos, "hello with Gemini back").Providers; len(p) != 2 || !g.h.Reported("antigravity") {
		t.Fatalf("hello with Gemini back: %+v", p)
	}
	recv(t, menu, "menu told the reported providers changed")
}
