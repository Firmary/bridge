// Package antigravity drives Google's Antigravity CLI, `agy`, so a person can run Firmary's AI features on their own
// Google AI plan (Gemini). It runs the person's own installed agy, unmodified, only through the interfaces Google's
// Antigravity terms (the "Do not abuse" paragraph) and FAQ permit: the Agent Client Protocol (`agy acp`), agy's own
// sign-in (`agy acp --login`) and ACP's logout. What it does and never does, against the terms checklist in
// reviews/antigravity-tos-2026-12-01/CHECKLIST.md:
//
//   - agy's sign-in stays inside agy (T1). agy signs in, keeps its token where it chooses (the system keychain, or a
//     file in the profile's HOME on a computer without one), refreshes it and uses it. This package never opens,
//     reads, copies or forwards it, and calls no Google endpoint itself: the plan, the models and whether anyone is
//     signed in come from agy's own ACP session (session/new), the Google account from the line agy prints when it
//     signs in, and nothing here reads a file of agy's at all (TestOpensNoFile).
//   - agy is unmodified and runs its own agent loop with its own tools and system prompt (T2, T4). Firmary's
//     instructions are appended to agy's prompt with ACP's _meta.antigravity.systemPrompt.append, and only when agy's
//     initialize answer offers that (T5); Firmary's tools reach agy only as an MCP server given in session/new.
//     agy asks the client before it acts on the computer (a command, a file outside its workspace): the Link, as the
//     person's client, allows Firmary's own MCP tools and declines everything else, and the turn goes on.
//   - One person's sign-in serves only that person (T6): agy runs with HOME set to the paired person's own profile
//     directory, and the Link signs agy out there when the pairing ends.
//   - The Link names itself to agy as what it is (T9), passes nothing that changes where agy keeps its sign-in or
//     whom it talks to (no SSH_CONNECTION, no AGY_ACP_FORCE_FILE_STORAGE, no internal flags; G2), and never retries
//     a turn. Its status is asked of agy at most once per StatusTTL unless a sign-in, sign-out or failed turn changed
//     it (T11).
package antigravity

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/Firmary/bridge/internal/brand"
	"github.com/Firmary/bridge/internal/driver"
	"github.com/Firmary/bridge/internal/proc"
	"github.com/Firmary/bridge/internal/protocol"
)

// ID is the provider id used in hello, signin_step and logs.
const ID = "antigravity"

// The Link names itself to agy as what it is, the way it does to Codex.
const (
	clientName  = brand.Command
	clientTitle = brand.Name
)

// StatusTTL is how long a status agy reported is reused before agy is asked again. Each ask starts agy, which asks
// Google for the plan and models, so it must not run per turn or in a tight loop. limit: Antigravity terms checklist
// T11 ("usage checks run when someone asks or on a slow timer (minutes, not seconds), not per turn").
const StatusTTL = 10 * time.Minute

// StatusRetry is how long a status check that failed for another reason than the sign-in (agy didn't start, a network
// error) is reused, so a hello or turn doesn't start agy again at once. A suspension is kept the full StatusTTL.
// limit: Antigravity terms checklist T11, as StatusTTL.
const StatusRetry = time.Minute

var (
	// ModelRe is what a model id may look like. It starts with a letter so it can never be read as a flag.
	ModelRe        = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._:\[\]-]{0,99}$`)
	machineNameRe  = protocol.MachineNameRe
	versionRe      = regexp.MustCompile(`\b([0-9]+\.[0-9]+\.[0-9]+)\b`)
	googleSignInRe = regexp.MustCompile(`https://accounts\.google\.com/o/oauth2/(?:v2/)?auth\?[A-Za-z0-9._~%&=+:/-]+`)
)

// Driver is the Antigravity driver.
type Driver struct {
	environ func() []string
	// candidates finds where agy may be installed; tests point it at a fake.
	candidates func() []string
	// extraEnv is set only by in-package tests (to tell a fake agy what to do).
	extraEnv      []string
	clientVersion string
	now           func() time.Time

	mu      sync.Mutex
	binary  string // the agy found by the last Ensure, "" if none
	version string
	seen    binaryStamp
	status  map[string]cachedStatus // by profile directory
	gen     map[string]uint64       // by profile directory, see generation
	epoch   uint64                  // moved on by ForgetAll, part of every generation
	probing map[string]*sync.Mutex  // by profile directory: one status check of agy at a time
}

type binaryStamp struct {
	path  string
	size  int64
	mtime time.Time
}

type cachedStatus struct {
	at      time.Time
	version string
	st      driver.ProviderStatus
	err     error         // the check's failure, returned again until it expires
	ttl     time.Duration // StatusTTL, or StatusRetry for a failure
}

// Option configures a Driver. Options exist for tests; production uses the defaults.
type Option func(*Driver)

// WithClientVersion sets the Link version agy is told in clientInfo (default "0.0.0-dev").
func WithClientVersion(v string) Option { return func(d *Driver) { d.clientVersion = v } }

// WithEnviron overrides the inherited environment source (default os.Environ).
func WithEnviron(f func() []string) Option { return func(d *Driver) { d.environ = f } }

// WithBinary looks for agy only at path.
func WithBinary(path string) Option {
	return func(d *Driver) { d.candidates = func() []string { return []string{path} } }
}

// New returns the driver. It downloads nothing: agy is the person's own install.
func New(opts ...Option) *Driver {
	d := &Driver{environ: os.Environ, candidates: Candidates, clientVersion: "0.0.0-dev", now: time.Now}
	for _, o := range opts {
		o(d)
	}
	return d
}

func (d *Driver) ID() string { return ID }

// Candidates are where Google's installer puts agy (~/.local/bin), then agy on PATH. The Link runs as the person, so
// this is their own install.
func Candidates() []string {
	name := "agy"
	if runtime.GOOS == "windows" {
		name = "agy.exe"
	}
	var out []string
	if home, err := os.UserHomeDir(); err == nil {
		out = append(out, filepath.Join(home, ".local", "bin", name))
	}
	if p, err := exec.LookPath(name); err == nil {
		out = append(out, p)
	}
	return out
}

// Ensure finds the person's own agy and asks it its version. The pin is ignored: agy updates itself, and a ticket
// names the version the last hello reported. Without agy installed it returns nil and Installed stays empty: Gemini
// is something a person adds, not something the Link sets up.
func (d *Driver) Ensure(ctx context.Context, _ driver.Pin) error {
	for _, path := range d.candidates() {
		info, err := os.Stat(path)
		if err != nil || info.IsDir() {
			continue
		}
		stamp := binaryStamp{path: path, size: info.Size(), mtime: info.ModTime()}
		d.mu.Lock()
		known := d.seen == stamp && d.version != ""
		d.mu.Unlock()
		if known {
			return nil
		}
		version, err := d.askVersion(ctx, path)
		if err != nil {
			continue
		}
		d.mu.Lock()
		d.binary, d.version, d.seen = path, version, stamp
		d.mu.Unlock()
		return nil
	}
	d.mu.Lock()
	d.binary, d.version, d.seen = "", "", binaryStamp{}
	d.mu.Unlock()
	return nil
}

// askVersion runs `agy --version`, which prints only its version and touches no sign-in.
func (d *Driver) askVersion(ctx context.Context, path string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	home, err := os.MkdirTemp("", "agy-version-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(home)
	cmd := proc.CommandContext(ctx, path, "--version")
	cmd.Dir = home
	cmd.Env = append(Env(d.environ(), home), d.extraEnv...)
	setProcessGroup(cmd)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &limitedWriter{w: &out, n: 4 << 10}, io.Discard
	if err := cmd.Run(); err != nil {
		return "", errors.New("agy --version failed")
	}
	m := versionRe.FindStringSubmatch(out.String())
	if m == nil {
		return "", errors.New("agy --version said no version")
	}
	return m[1], nil
}

// Installed returns agy's version and path, or empty strings before Ensure found it.
func (d *Driver) Installed() (version, path string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.version, d.binary
}

// home is the profile's HOME for agy: everything agy keeps (its settings, sign-in file if it uses one, conversations)
// is the paired person's alone. workRoot holds each turn's own empty workspace.
func home(p driver.Profile) string     { return filepath.Join(p.Dir, "home") }
func workRoot(p driver.Profile) string { return filepath.Join(p.Dir, "work") }

func makeDirs(p driver.Profile) error {
	for _, dir := range []string{p.Dir, home(p), workRoot(p)} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	return nil
}

// command builds an agy invocation in profile p: the cleaned environment with the profile's HOME, in dir.
func (d *Driver) command(ctx context.Context, bin string, p driver.Profile, dir string, args ...string) *exec.Cmd {
	cmd := proc.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Env = append(Env(d.environ(), home(p)), d.extraEnv...)
	setProcessGroup(cmd)
	return cmd
}

// generation is profile p's status generation. forget moves it on, so a status agy was asked before a sign-in,
// sign-out or failed turn is never kept after it.
func (d *Driver) generation(p driver.Profile) uint64 {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.gen[p.Dir] + d.epoch
}

// ForgetAll drops every profile's cached status: another process (a sign-in or sign-out in the terminal) may have
// changed one.
func (d *Driver) ForgetAll() {
	d.mu.Lock()
	clear(d.status)
	d.epoch++
	d.mu.Unlock()
}

// forget drops profile p's cached status, so the next Status asks agy.
func (d *Driver) forget(p driver.Profile) {
	d.mu.Lock()
	delete(d.status, p.Dir)
	if d.gen == nil {
		d.gen = map[string]uint64{}
	}
	d.gen[p.Dir]++
	d.mu.Unlock()
}

// remember keeps st as profile p's status, asked of agy under version while the generation was gen.
func (d *Driver) remember(p driver.Profile, gen uint64, version string, st driver.ProviderStatus) {
	d.keep(p, gen, cachedStatus{version: version, st: st, ttl: StatusTTL}, false)
}

// rememberFailure keeps a failed status check, so agy isn't asked again at once (terms checklist T11). A suspension
// is kept as long as a status: nothing asks Google about a suspended account more often (T8), and caching it advances
// the profile's generation so an overlapping turn that captured an earlier generation cannot overwrite it with stale
// signed-in status.
func (d *Driver) rememberFailure(p driver.Profile, gen uint64, version string, err error) {
	ttl := StatusRetry
	advance := false
	if f, ok := err.(*driver.Failure); ok && f.Class == protocol.ClassAuth {
		ttl = StatusTTL
		advance = f.Pattern == "account_suspended"
	}
	d.keep(p, gen, cachedStatus{version: version, st: failedStatus(p, version, err), err: err, ttl: ttl}, advance)
}

// failedStatus is the status a failed check reports. A suspended account keeps its Google account, so Firmary knows
// which account Google suspended and lifts it only when that same account signs back in (terms checklist G10).
func failedStatus(p driver.Profile, version string, err error) driver.ProviderStatus {
	st := driver.ProviderStatus{Installed: version}
	if f, ok := err.(*driver.Failure); ok && f.Pattern == "account_suspended" {
		st.AccountEmail = recordedAccount(p)
	}
	return st
}

func (d *Driver) keep(p driver.Profile, gen uint64, c cachedStatus, advance bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.gen[p.Dir]+d.epoch != gen {
		return
	}
	if d.status == nil {
		d.status = map[string]cachedStatus{}
	}
	c.at = d.now()
	d.status[p.Dir] = c
	if advance {
		if d.gen == nil {
			d.gen = map[string]uint64{}
		}
		d.gen[p.Dir]++
	}
}

// Status reports the profile's sign-in as agy itself reports it: an ACP session/new, which agy answers with
// "Authentication required" when nobody is signed in, else with the plan (tier) and the models it offers. agy names
// the Google account only when it signs in, so the email is the one the Link's last sign-in in this profile recorded
// (recordedAccount). A suspended account is an auth/account_suspended Failure, never "signed out", so Firmary tells
// the person instead of asking them to sign in again (terms checklist T8); its status still carries the email. The
// answer is reused for StatusTTL, a failure for StatusRetry.
func (d *Driver) Status(ctx context.Context, p driver.Profile) (driver.ProviderStatus, error) {
	_ = d.Ensure(ctx, driver.Pin{})
	version, bin := d.Installed()
	if bin == "" {
		return driver.ProviderStatus{}, nil
	}
	cached := func() (driver.ProviderStatus, error, bool) {
		d.mu.Lock()
		defer d.mu.Unlock()
		c, ok := d.status[p.Dir]
		return c.st, c.err, ok && c.version == version && d.now().Sub(c.at) < c.ttl
	}
	if st, err, ok := cached(); ok {
		return st, err
	}
	// One check of agy per profile at a time: a caller that waited takes the answer the check before it kept.
	d.mu.Lock()
	if d.probing == nil {
		d.probing = map[string]*sync.Mutex{}
	}
	if d.probing[p.Dir] == nil {
		d.probing[p.Dir] = &sync.Mutex{}
	}
	one := d.probing[p.Dir]
	d.mu.Unlock()
	one.Lock()
	defer one.Unlock()
	if st, err, ok := cached(); ok {
		return st, err
	}
	if err := makeDirs(p); err != nil {
		return driver.ProviderStatus{Installed: version}, err
	}
	gen := d.generation(p)
	pctx := ctx
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	st := driver.ProviderStatus{Installed: version}
	s, signedIn, err := d.probe(ctx, bin, p)
	if err != nil {
		if pctx.Err() == nil { // the caller giving up says nothing about agy
			d.rememberFailure(p, gen, version, err)
		}
		return failedStatus(p, version, err), err
	}
	if signedIn {
		st.SignedIn, st.AccountType, st.Models, st.AccountEmail = true, s.Tier, s.Models, recordedAccount(p)
	}
	d.remember(p, gen, version, st)
	return st, nil
}

// probe asks agy over ACP whether the profile is signed in, with the session it opens if so. The session is closed
// with the process; no prompt is sent.
func (d *Driver) probe(ctx context.Context, bin string, p driver.Profile) (session, bool, error) {
	dir, err := os.MkdirTemp(workRoot(p), "status-")
	if err != nil {
		return session{}, false, err
	}
	defer os.RemoveAll(dir)
	cmd := d.command(ctx, bin, p, dir, "acp")
	cmd.Stderr = io.Discard
	c, err := startACP(cmd)
	if err != nil {
		return session{}, false, err
	}
	defer c.close()
	if _, err := d.initialize(ctx, c); err != nil {
		return session{}, false, err
	}
	res, rerr, err := c.call(ctx, "session/new", map[string]any{"cwd": dir, "mcpServers": []any{}})
	if err != nil {
		return session{}, false, err
	}
	if rerr != nil {
		switch class, pattern := Classify(rerr.text()); {
		case pattern == "account_suspended":
			return session{}, false, &driver.Failure{Class: class, Pattern: pattern}
		case class == protocol.ClassAuth:
			return session{}, false, nil
		}
		return session{}, false, errors.New("agy refused a session")
	}
	s, ok := parseSession(res)
	if !ok {
		return session{}, false, errors.New("agy's session is unreadable")
	}
	return s, true, nil
}

// Kinds: agy's sign-in shows a Google link whose page ends on a code the person pastes back, on any computer.
func (d *Driver) Kinds() []string { return []string{driver.SignInPasteCode} }

// SignInTimeout bounds one sign-in, as long as the person may take to open the link and paste the code.
const SignInTimeout = 15 * time.Minute

// SignIn runs agy's own Google sign-in in the profile: `agy acp --login` prints Google's link, the person opens it,
// signs in themselves and pastes the code Google's page shows, which goes to agy's standard input. Only Google's own
// link is passed on; nothing else agy prints is kept. SignIn returns nil only if agy then reports the profile signed
// in.
func (d *Driver) SignIn(ctx context.Context, p driver.Profile, kind string, ui driver.SignInUI) error {
	if kind != driver.SignInPasteCode {
		return &driver.Failure{Class: protocol.ClassPolicy, Pattern: "signin_kind_invalid"}
	}
	if ui.Code == nil {
		return &driver.Failure{Class: protocol.ClassPolicy, Pattern: "signin_code_unavailable"}
	}
	step := ui.Step
	if step == nil {
		step = func(driver.SignInStep) {}
	}
	_ = d.Ensure(ctx, driver.Pin{})
	_, bin := d.Installed()
	if bin == "" {
		return &driver.Failure{Class: protocol.ClassFatal, Pattern: "provider_not_installed"}
	}
	if err := makeDirs(p); err != nil {
		return &driver.Failure{Class: protocol.ClassFatal, Pattern: "profile_unavailable"}
	}
	ctx, cancel := context.WithTimeout(ctx, SignInTimeout)
	defer cancel()
	d.forget(p)
	cmd := d.command(ctx, bin, p, home(p), "acp", "--login")
	in, err := cmd.StdinPipe()
	if err != nil {
		return &driver.Failure{Class: protocol.ClassFatal, Pattern: "spawn_failed"}
	}
	found := make(chan string, 1)
	sc := &linkScanner{found: found}
	cmd.Stdout, cmd.Stderr = sc, sc
	if err := cmd.Start(); err != nil {
		return &driver.Failure{Class: protocol.ClassFatal, Pattern: "spawn_failed"}
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	var runErr error
	select {
	case url := <-found:
		step(driver.SignInStep{Kind: driver.SignInPasteCode, URL: url})
		code, cerr := ui.Code(ctx)
		code = strings.TrimSpace(code)
		if cerr != nil || code == "" || len(code) > 4096 || strings.ContainsAny(code, " \t\r\n") {
			in.Close()
			cancel()
			<-exited
			if ctx.Err() != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return &driver.Failure{Class: protocol.ClassTransient, Pattern: "signin_timeout"}
			}
			if cerr != nil {
				return &driver.Failure{Class: protocol.ClassFatal, Pattern: "cancelled"}
			}
			return &driver.Failure{Class: protocol.ClassAuth, Pattern: "signin_code_invalid"}
		}
		_, _ = io.WriteString(in, code+"\n")
		in.Close()
		runErr = <-exited
	case runErr = <-exited:
		if ctx.Err() == nil {
			return &driver.Failure{Class: protocol.ClassFatal, Pattern: "signin_link_missing"}
		}
	}
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return &driver.Failure{Class: protocol.ClassTransient, Pattern: "signin_timeout"}
	case ctx.Err() != nil:
		return &driver.Failure{Class: protocol.ClassFatal, Pattern: "cancelled"}
	case runErr != nil:
		return &driver.Failure{Class: protocol.ClassAuth, Pattern: "signin_failed"}
	}
	// The Google account agy just said it signed in as, so Firmary can tell whether a suspended account is the one
	// signing back in (terms checklist G10).
	recordAccount(p, sc.account())
	// A status asked while the person was signing in said signed out: ask agy again.
	d.forget(p)
	st, err := d.Status(context.WithoutCancel(ctx), p)
	if f, ok := err.(*driver.Failure); ok {
		return f // signed in to a suspended account: said as it is (T8)
	}
	if err != nil || !st.SignedIn {
		return &driver.Failure{Class: protocol.ClassAuth, Pattern: "not_signed_in"}
	}
	return nil
}

// linkScanner reads agy's login output: it finds Google's sign-in link and sends it once, and afterwards the Google
// account agy says it signed in as (account). The output is kept in memory, bounded, only for that; nothing else in it
// is passed on.
type linkScanner struct {
	mu    sync.Mutex
	buf   []byte
	sent  bool
	found chan<- string
}

func (s *linkScanner) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buf) > 64<<10 {
		return len(p), nil
	}
	s.buf = append(s.buf, p...)
	// The link is whole once a line ends after it.
	if i := bytes.LastIndexByte(s.buf, '\n'); i >= 0 && !s.sent {
		if url := googleSignInRe.Find(s.buf[:i]); url != nil {
			s.sent = true
			s.found <- string(url)
		}
	}
	return len(p), nil
}

// account is the email agy's output says it signed in as, "" if it named none.
func (s *linkScanner) account() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return signedInAs(string(s.buf))
}

// SignOut signs agy out of the profile with ACP's logout, agy's own: it removes the sign-in wherever agy keeps it.
func (d *Driver) SignOut(ctx context.Context, p driver.Profile) error {
	_ = d.Ensure(ctx, driver.Pin{})
	_, bin := d.Installed()
	if bin == "" {
		return errors.New("provider not installed")
	}
	if err := makeDirs(p); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	d.forget(p)
	cmd := d.command(ctx, bin, p, home(p), "acp")
	cmd.Stderr = io.Discard
	c, err := startACP(cmd)
	if err != nil {
		return err
	}
	defer c.close()
	if _, err := d.initialize(ctx, c); err != nil {
		return err
	}
	if _, rerr, err := c.call(ctx, "logout", map[string]any{}); err != nil || rerr != nil {
		return errors.New("logout failed")
	}
	recordAccount(p, "")
	// A status that was being asked during the logout may have kept "signed in".
	d.forget(p)
	return nil
}

type limitedWriter struct {
	w io.Writer
	n int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if l.n <= 0 {
		return len(p), nil
	}
	q := p
	if int64(len(q)) > l.n {
		q = q[:l.n]
	}
	n, err := l.w.Write(q)
	l.n -= int64(n)
	if err != nil {
		return n, err
	}
	return len(p), nil
}
