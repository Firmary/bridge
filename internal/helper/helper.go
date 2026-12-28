// Package helper decides whether a turn may run, then runs it with the driver of the provider app its ticket names. It is the Link's half of
// "only you, for your own actions": a turn runs only for a valid, unused ticket issued for this device and its
// paired user and firm, for exactly this prompt, on a provider account type the ticket allows.
package helper

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"time"

	"github.com/Firmary/bridge/internal/driver"
	"github.com/Firmary/bridge/internal/launch"
	"github.com/Firmary/bridge/internal/logx"
	"github.com/Firmary/bridge/internal/pairing"
	"github.com/Firmary/bridge/internal/protocol"
	"github.com/Firmary/bridge/internal/ticket"
)

// Adapter ids: the router adapters this Link serves, one per provider app.
const (
	AdapterClaudeCode  = "helper-claude-code"
	AdapterCodex       = "helper-codex"
	AdapterAntigravity = "helper-antigravity"
)

// AdapterID is the Claude Code adapter (kept for callers from before Codex).
const AdapterID = AdapterClaudeCode

// Provider is one provider app the Link runs turns on: the adapter a ticket names and the driver that serves it.
type Provider struct {
	Adapter string
	Driver  driver.Driver
}

// Helper handles turns for one device (the Link's turn policy).
type Helper struct {
	// Providers are the provider apps, in the order hello reports them.
	Providers []Provider
	Verifier  *ticket.Verifier
	DataDir   string
	Version   string
	Ring      string
	// Env is the Firmary environment ("prod", "dev" or "local"). It decides which endpoints a turn's Firmary tools
	// may use (launch.TurnFirmary); any other value refuses every turn that has them.
	Env string
	Log *logx.Logger
	// TurnTimeout bounds one turn; zero means DefaultTurnTimeout.
	TurnTimeout time.Duration
	// Disabled, if set, reports an adapter Firmary's signed update manifest paused (disabledAdapters).
	Disabled func(adapter string) bool
	// HelloExtra, if set, adds the reconnect reason and any rolled-back update to a hello.
	HelloExtra func(*protocol.Hello)
	// HelloBudget bounds how long Hello waits for the provider status checks; zero means DefaultHelloBudget.
	HelloBudget time.Duration
	// Changed, if set, is called when a status check that outlasted a hello finishes with a state other than the
	// one that hello reported, so the Link sends a fresh hello.
	Changed func()
	// ReportedChanged, if set, is called when a hello reports a different set of providers than the one before (the
	// relay named Gemini, or its kill switch went on or off), so the person's menu shows the same set.
	ReportedChanged func()

	mu      sync.Mutex
	running map[string]context.CancelFunc
	held    bool
	// reported are the providers the last hello reported.
	reported []string

	statusMu sync.Mutex
	checks   map[string]*statusCheck          // the status check running for each profile directory
	last     map[string]protocol.ProviderInfo // each profile directory's last status result
}

// DefaultHelloBudget is how long Hello waits for the provider status checks, well inside the 30 seconds the relay
// allows between welcome and hello. A first check on a fresh profile can take nearly that long; one still running
// when the budget ends is reported as its last known result (signed out if there is none), and Changed follows
// when it finishes.
const DefaultHelloBudget = 5 * time.Second

// statusCheck is one provider status check; done closes when st and err are set. next is the check queued to run
// when this one ends.
type statusCheck struct {
	done chan struct{}
	st   driver.ProviderStatus
	err  error
	next *statusCheck
}

// DefaultTurnTimeout ends a turn that hangs (for example a stalled provider connection), so it can't leak a
// provider process indefinitely.
const DefaultTurnTimeout = 15 * time.Minute

// Profile is the paired user's profile directory for a provider app. User ids are validated by the pairing record.
func Profile(dataDir string, rec pairing.Record, providerID string) driver.Profile {
	return driver.Profile{UserID: rec.UserID, Dir: filepath.Join(dataDir, "profiles", rec.UserID, providerID)}
}

// Profile is the paired user's profile for d.
func (h *Helper) Profile(rec pairing.Record, d driver.Driver) driver.Profile {
	return Profile(h.DataDir, rec, d.ID())
}

// provider returns the provider serving adapter.
func (h *Helper) provider(adapter string) (Provider, bool) {
	for _, p := range h.Providers {
		if p.Adapter == adapter {
			return p, true
		}
	}
	return Provider{}, false
}

// statusCheck returns a status check of d's profile that starts after this call, so its result is never older than
// the caller's question (a sign-in or sign-out may have just changed the account). One check runs per profile at a
// time: if one is running, the caller gets the check queued behind it, shared with everyone else who asked
// meanwhile. A check runs to its end even if its callers stop waiting (each driver bounds its own), and its result
// is kept for the next hello.
func (h *Helper) statusCheck(ctx context.Context, prof driver.Profile, d driver.Driver) *statusCheck {
	h.statusMu.Lock()
	defer h.statusMu.Unlock()
	if h.checks == nil {
		h.checks, h.last = map[string]*statusCheck{}, map[string]protocol.ProviderInfo{}
	}
	running := h.checks[prof.Dir]
	if running == nil {
		c := &statusCheck{done: make(chan struct{})}
		h.checks[prof.Dir] = c
		go h.runStatus(context.WithoutCancel(ctx), prof, d, c)
		return c
	}
	if running.next == nil {
		running.next = &statusCheck{done: make(chan struct{})}
	}
	return running.next
}

// runStatus runs c, then the check queued behind it.
func (h *Helper) runStatus(ctx context.Context, prof driver.Profile, d driver.Driver, c *statusCheck) {
	for c != nil {
		c.st, c.err = d.Status(ctx, prof)
		h.statusMu.Lock()
		if c.err == nil {
			h.last[prof.Dir] = providerInfo(d.ID(), c.st)
		}
		next := c.next
		if next != nil {
			h.checks[prof.Dir] = next
		} else {
			delete(h.checks, prof.Dir)
		}
		h.statusMu.Unlock()
		close(c.done)
		c = next
	}
}

// wait waits for c until ctx ends, and reports whether c finished.
func (c *statusCheck) wait(ctx context.Context) bool {
	select {
	case <-c.done:
		return true
	default:
	}
	select {
	case <-c.done:
		return true
	case <-ctx.Done():
		return false
	}
}

func providerInfo(id string, st driver.ProviderStatus) protocol.ProviderInfo {
	return protocol.ProviderInfo{
		ID: id, PinnedVersion: st.Installed, SignedIn: st.SignedIn, AccountType: st.AccountType,
		OrgID: st.OrgID, AccountEmail: st.AccountEmail, Managed: st.Managed, Models: slices.Clone(st.Models),
	}
}

// sameInfo reports whether two provider reports say the same.
func sameInfo(a, b protocol.ProviderInfo) bool {
	am, bm := a.Models, b.Models
	a.Models, b.Models = nil, nil
	return reflect.DeepEqual(a, b) && slices.Equal(am, bm)
}

// Reported reports whether the last hello reported provider id, which the relay then accepts.
func (h *Helper) Reported(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Contains(h.reported, id)
}

// Hello reports versions and the state of every provider app the relay accepts: protocol.BaseProviders, and those
// in relayProviders unless Firmary's kill switch paused their adapter (then they are gone from Firmary's screens
// until the switch is off again; the base providers stay reported because the relay needs them, and their turns are
// refused as adapter_disabled). The status checks run at once and Hello waits for them for at most HelloBudget, so the relay
// gets its hello in time however slow a provider is. A provider the relay doesn't accept is neither checked nor
// reported, and the relay never sends it a turn.
func (h *Helper) Hello(ctx context.Context, rec pairing.Record, relayProviders []string) protocol.Hello {
	budget := h.HelloBudget
	if budget <= 0 {
		budget = DefaultHelloBudget
	}
	wctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	var providers []Provider
	var ids []string
	for _, p := range h.Providers {
		id := p.Driver.ID()
		named := slices.Contains(relayProviders, id) && (h.Disabled == nil || !h.Disabled(p.Adapter))
		if slices.Contains(protocol.BaseProviders, id) || named {
			providers = append(providers, p)
			ids = append(ids, id)
		}
	}
	h.mu.Lock()
	changed := !slices.Equal(h.reported, ids)
	h.reported = ids
	h.mu.Unlock()
	if changed && h.ReportedChanged != nil {
		h.ReportedChanged()
	}
	checks := make([]*statusCheck, len(providers))
	for i, p := range providers {
		checks[i] = h.statusCheck(ctx, h.Profile(rec, p.Driver), p.Driver)
	}
	infos := []protocol.ProviderInfo{}
	for i, p := range providers {
		id, c := p.Driver.ID(), checks[i]
		if c.wait(wctx) {
			if c.err != nil {
				h.Log.Log(logx.ProviderStatus, logx.Fields{Provider: id, Reason: "status_failed"})
			}
			infos = append(infos, providerInfo(id, c.st))
			continue
		}
		h.Log.Log(logx.ProviderStatus, logx.Fields{Provider: id, Reason: "status_pending"})
		h.statusMu.Lock()
		reported, ok := h.last[h.Profile(rec, p.Driver).Dir]
		h.statusMu.Unlock()
		if !ok {
			reported = protocol.ProviderInfo{ID: id}
		}
		infos = append(infos, reported)
		go func() {
			<-c.done
			// A check that named a sign-in problem (Gemini's account_suspended) after a hello that said signed in, or
			// that named the suspended account's email the hello didn't have, changes the report too: the next hello
			// reports the provider's status as it now stands.
			var f *driver.Failure
			named := errors.As(c.err, &f) && f.Class == protocol.ClassAuth &&
				(reported.SignedIn || c.st.AccountEmail != reported.AccountEmail)
			if (c.err == nil && !sameInfo(providerInfo(id, c.st), reported) || named) && h.Changed != nil {
				h.Changed()
			}
		}()
	}
	hello := protocol.Hello{
		Type:          protocol.TypeHello,
		HelperVersion: h.Version,
		OS:            runtime.GOOS,
		Arch:          HelloArch(runtime.GOARCH),
		Ring:          h.Ring,
		Providers:     infos,
		// Consent screens arrive with the setup slice; until then nothing beyond revision 0 is accepted.
		AcceptedConsentRevision: 0,
		Launch:                  launch.Capabilities(),
	}
	if h.HelloExtra != nil {
		h.HelloExtra(&hello)
	}
	return hello
}

// Idle reports whether no turn is running. The updater swaps versions only then.
func (h *Helper) Idle() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.running) == 0 && !h.held
}

// Hold stops new turns from starting (they are refused as busy) if none is running, and reports whether it did.
// Release undoes it. The updater holds the Link while it restarts into a new version.
func (h *Helper) Hold() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.running) > 0 || h.held {
		return false
	}
	h.held = true
	return true
}

// Release lets turns start again after Hold.
func (h *Helper) Release() {
	h.mu.Lock()
	h.held = false
	h.mu.Unlock()
}

// HelloArch is the protocol's name for a Go architecture: amd64 is "x64".
func HelloArch(goarch string) string {
	if goarch == "amd64" {
		return "x64"
	}
	return goarch
}

// Cancel stops a running turn.
func (h *Helper) Cancel(turnID string) {
	h.mu.Lock()
	cancel, ok := h.running[turnID]
	h.mu.Unlock()
	if ok {
		h.Log.Log(logx.TurnCancel, logx.Fields{TicketID: turnID})
		cancel()
	}
}

// checkTurn returns ("", "") with the turn's launch profile and Firmary credential if its ticket, profile and
// credential allow it to run, else an error class and a reason code. It doesn't touch the provider.
func (h *Helper) checkTurn(rec pairing.Record, t protocol.Turn) (ticket.Claims, launch.Profile, *launch.Firmary, string, string) {
	c, lp, class, reason := h.checkTicket(rec, t)
	if reason != "" {
		return c, lp, nil, class, reason
	}
	// The credential isn't signed by the ticket: it is checked against the signed profile and this Link's environment.
	fm, err := launch.TurnFirmary(lp, t.Firmary, h.Env)
	if err != nil {
		return c, lp, nil, protocol.ClassPolicy, string(launch.ReasonFirmaryInvalid)
	}
	return c, lp, fm, "", ""
}

// checkTicket returns ("", "") and the turn's launch profile if its ticket and profile allow it to run, else an error
// class and a reason code.
func (h *Helper) checkTicket(rec pairing.Record, t protocol.Turn) (ticket.Claims, launch.Profile, string, string) {
	var lp launch.Profile
	c, err := h.Verifier.Verify(t.Ticket)
	if err != nil {
		reason := "ticket_invalid"
		if r, ok := err.(ticket.Reason); ok {
			reason = string(r)
		}
		return c, lp, protocol.ClassPolicy, reason
	}
	switch {
	case c.TicketID != t.TurnID:
		return c, lp, protocol.ClassPolicy, "turn_id_mismatch"
	case c.DeviceID != rec.DeviceID:
		return c, lp, protocol.ClassPolicy, "not_this_device"
	case c.UserID != rec.UserID:
		return c, lp, protocol.ClassPolicy, "not_paired_user"
	case c.FirmID != rec.FirmID:
		return c, lp, protocol.ClassPolicy, "not_paired_firm"
	case !h.serves(c.Adapter):
		return c, lp, protocol.ClassPolicy, "adapter_mismatch"
	case h.Disabled != nil && h.Disabled(c.Adapter):
		// Paused by Firmary's signed update manifest, for a Link that was offline when the server stopped it.
		return c, lp, protocol.ClassPolicy, "adapter_disabled"
	case t.Schema != nil && *t.Schema == "":
		// An empty schema would hash like an absent one.
		return c, lp, protocol.ClassPolicy, "schema_empty"
	case t.PromptHash() != c.PromptHash:
		return c, lp, protocol.ClassPolicy, "prompt_hash_mismatch"
	case t.Schema != nil:
		return c, lp, protocol.ClassPolicy, "schema_unsupported"
	case t.Profile == "":
		// Required: the ticket's profileHash binds a profile the relay must forward.
		return c, lp, protocol.ClassPolicy, string(launch.ReasonInvalid)
	case protocol.ProfileHash(t.Profile) != c.ProfileHash:
		return c, lp, protocol.ClassPolicy, "profile_hash_mismatch"
	// The signed automation and published version identify the schedule, independently of data-use consent.
	case c.Trigger.Kind == "personal_schedule" && (c.Trigger.AutomationID == "" || c.Trigger.ConsentRevision < 1):
		return c, lp, protocol.ClassPolicy, string(ticket.ReasonMissingClaims)
	case c.Trigger.Kind != "interactive" && c.Trigger.Kind != "personal_schedule":
		return c, lp, protocol.ClassPolicy, "trigger_unsupported"
	}
	// Only bytes the ticket signed are parsed. Anything outside the ceiling refuses the whole turn.
	if lp, err = launch.Parse(t.Profile); err != nil {
		reason := launch.ReasonInvalid
		if r, ok := err.(launch.Reason); ok {
			reason = r
		}
		return c, lp, protocol.ClassPolicy, string(reason)
	}
	return c, lp, "", ""
}

func (h *Helper) serves(adapter string) bool {
	_, ok := h.provider(adapter)
	return ok
}

// checkProvider returns ("", "") if the profile's provider login may run the ticket's turn, else an error class and
// a reason code. Call it only while holding the turn slot: Status may prepare the provider profile, which must not
// happen under a running turn.
func (h *Helper) checkProvider(ctx context.Context, rec pairing.Record, d driver.Driver, c ticket.Claims) (string, string) {
	check := h.statusCheck(ctx, h.Profile(rec, d), d)
	if !check.wait(ctx) {
		return protocol.ClassTransient, "status_failed"
	}
	st, err := check.st, check.err
	switch {
	case err != nil:
		// A provider that named the failure (Gemini's account_suspended) is reported as it said.
		if f, ok := err.(*driver.Failure); ok {
			return f.Class, f.Pattern
		}
		return protocol.ClassTransient, "status_failed"
	case st.Installed == "":
		return protocol.ClassFatal, "provider_not_installed"
	case st.Installed != c.Pin:
		return protocol.ClassPolicy, "pin_mismatch"
	case !st.SignedIn:
		return protocol.ClassAuth, "not_signed_in"
	case st.AccountType == "" || !slices.Contains(c.AccountTypes, st.AccountType):
		return protocol.ClassPolicy, "account_type_not_allowed"
	case c.ProviderOrgIDs != nil && (st.OrgID == "" || !slices.Contains(c.ProviderOrgIDs, st.OrgID)):
		// Present means "only these provider organisations"; an empty list allows none.
		return protocol.ClassPolicy, "provider_org_not_allowed"
	case c.ProviderOrgIDs == nil && slices.Contains(protocol.BusinessAccountTypes[d.ID()], st.AccountType):
		// D7: a business plan runs firm work only in the firm's own organisation, so it needs the claim.
		return protocol.ClassPolicy, "provider_org_not_allowed"
	}
	return "", ""
}

// profileLocker is implemented by drivers (Codex) that serialize turns and sign-ins per profile. Holding the
// profile lock across checkProvider and Run prevents a sign-in from changing the account between the organisation
// check and the provider process starting.
type profileLocker interface {
	WithProfileLock(ctx context.Context, p driver.Profile, fn func(context.Context) error) error
}

// HandleTurn checks and runs one turn. It always emits exactly one terminal event.
func (h *Helper) HandleTurn(ctx context.Context, rec pairing.Record, t protocol.Turn, emit func(protocol.StreamEvent)) {
	started := time.Now()
	provider := ""
	reject := func(c ticket.Claims, class, reason string) {
		h.Log.Log(logx.TurnRejected, logx.Fields{TicketID: c.TicketID, Provider: provider, ErrorClass: class, Reason: reason})
		emit(protocol.Error(class, reason))
	}
	c, lp, fm, class, reason := h.checkTurn(rec, t)
	if reason != "" {
		reject(c, class, reason)
		return
	}
	p, _ := h.provider(c.Adapter)
	drv := p.Driver
	provider = drv.ID()

	// Register the turn before asking the provider, so a turn refused as busy while an update holds the Link never
	// touches a provider profile.
	h.mu.Lock()
	if h.running == nil {
		h.running = map[string]context.CancelFunc{}
	}
	if h.held {
		h.mu.Unlock()
		reject(c, protocol.ClassTransient, "busy")
		return
	}
	timeout := h.TurnTimeout
	if timeout <= 0 {
		timeout = DefaultTurnTimeout
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	h.running[c.TicketID] = cancel
	h.mu.Unlock()
	// The slot is freed before the terminal event goes out: the relay may send the next turn as soon as it sees it,
	// and that turn must not be refused as busy.
	var freeOnce sync.Once
	free := func() {
		freeOnce.Do(func() {
			h.mu.Lock()
			delete(h.running, c.TicketID)
			h.mu.Unlock()
		})
	}
	defer func() {
		free()
		cancel()
	}()

	prof := h.Profile(rec, drv)
	runTurn := func(tctx context.Context) {
		if class, reason := h.checkProvider(tctx, rec, drv, c); reason != "" {
			free()
			reject(c, class, reason)
			return
		}

		// Waiting for the profile lock or provider status can outlast the signed ticket.
		if c.Expired(time.Now()) {
			free()
			reject(c, protocol.ClassPolicy, string(ticket.ReasonExpired))
			return
		}
		h.Log.Log(logx.TurnStart, logx.Fields{TicketID: c.TicketID, Provider: provider, Model: c.Model, Version: c.Pin})
		var done logx.Fields
		var windows []logx.Window
		err := drv.Run(tctx, prof, driver.Turn{
			ID: c.TicketID, Model: c.Model, Context: t.Context, Prompt: t.Prompt, MaxOutputTokens: c.MaxOutputTokens, Launch: lp,
			Firmary: fm,
		}, func(e protocol.StreamEvent) {
			switch e.T {
			case protocol.EvUsage:
				windows = windows[:0]
				for _, w := range e.Windows {
					windows = append(windows, logx.Window{Name: w.Window, UsedPercent: w.UsedPercent, ResetsAt: w.ResetsAt})
				}
			case protocol.EvLimit:
				h.Log.Log(logx.ProviderLimitHit, logx.Fields{TicketID: c.TicketID, Provider: provider})
			case protocol.EvDone:
				if e.Tokens != nil {
					done.InputTokens, done.OutputTokens = e.Tokens.Input, e.Tokens.Output
				}
			}
			if e.T == protocol.EvDone || e.T == protocol.EvError {
				free()
			}
			emit(e)
		})
		f := logx.Fields{TicketID: c.TicketID, Provider: provider, Model: c.Model, DurationMs: time.Since(started).Milliseconds(),
			InputTokens: done.InputTokens, OutputTokens: done.OutputTokens, Windows: windows}
		if err != nil {
			f.ErrorClass, f.Pattern = protocol.ClassFatal, "internal"
			if fail, ok := err.(*driver.Failure); ok {
				f.ErrorClass, f.Pattern = fail.Class, fail.Pattern
			}
			h.Log.Log(logx.TurnError, f)
			return
		}
		h.Log.Log(logx.TurnDone, f)
	}
	if locker, ok := drv.(profileLocker); ok {
		if err := locker.WithProfileLock(rctx, prof, func(lctx context.Context) error {
			runTurn(lctx)
			return nil
		}); err != nil {
			free()
			if errors.Is(err, context.DeadlineExceeded) {
				reject(c, protocol.ClassTransient, "turn_timeout")
			} else {
				reject(c, protocol.ClassFatal, "cancelled")
			}
		}
		return
	}
	runTurn(rctx)
}
