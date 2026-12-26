package antigravity

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Firmary/bridge/internal/driver"
	"github.com/Firmary/bridge/internal/driver/prompt"
	"github.com/Firmary/bridge/internal/launch"
	"github.com/Firmary/bridge/internal/protocol"
)

// fake returns a driver whose agy is the fake (this test binary) in mode, and the fake's log.
func fake(t *testing.T, mode string, inherited ...string) (*Driver, driver.Profile, func() []map[string]any) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "agy.log")
	d := New(WithBinary(exe), WithClientVersion("0.4.0"), WithEnviron(func() []string { return inherited }))
	d.extraEnv = []string{"FAKE_AGY=" + mode, "FAKE_AGY_LOG=" + log}
	p := driver.Profile{UserID: "user-1", Dir: filepath.Join(t.TempDir(), "profiles", "user-1", ID)}
	read := func() []map[string]any {
		b, _ := os.ReadFile(log)
		var out []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var m map[string]any
			if json.Unmarshal([]byte(line), &m) == nil {
				out = append(out, m)
			}
		}
		return out
	}
	return d, p, read
}

func signIn(t *testing.T, d *Driver, p driver.Profile, code string) (driver.SignInStep, error) {
	t.Helper()
	var step driver.SignInStep
	err := d.SignIn(context.Background(), p, driver.SignInPasteCode, driver.SignInUI{
		Step: func(s driver.SignInStep) { step = s },
		Code: func(context.Context) (string, error) { return code, nil },
	})
	return step, err
}

func firmaryTurn() driver.Turn {
	return driver.Turn{
		ID: "t1", Model: "gemini-4-neon", Context: "ctx", Prompt: "Look up Acme LLC", MaxOutputTokens: 4096,
		Launch:  launch.Profile{Effort: "max", Tools: []string{launch.ToolFirmary}},
		Firmary: &launch.Firmary{URL: "https://app.firmary.app/api/mcp", AccessToken: "fmcp_" + strings.Repeat("a", 43)},
	}
}

// TestSignInStatusTurnSignOut is a whole Gemini day through the fake agy: signed out, agy's own sign-in with the code
// Google's page shows, the plan and models agy reports, a turn with Firmary's tools, and agy's own sign-out.
func TestSignInStatusTurnSignOut(t *testing.T) {
	ctx := context.Background()
	d, p, log := fake(t, "ok", "PATH="+os.Getenv("PATH"), "HOME=/home/someone", "SSH_CONNECTION=127.0.0.1 0 127.0.0.1 0",
		"AGY_ACP_FORCE_FILE_STORAGE=1", "GEMINI_API_KEY=key", "GOOGLE_APPLICATION_CREDENTIALS=/creds.json",
		"DBUS_SESSION_BUS_ADDRESS=unix:path=/run/user/1000/bus", "LANG=en_US.UTF-8")

	st, err := d.Status(ctx, p)
	if err != nil || st.Installed != fakeVersion || st.SignedIn {
		t.Fatalf("before sign-in: %+v %v", st, err)
	}
	if _, err := signIn(t, d, p, "not-the-code"); err == nil {
		t.Fatal("a code agy refused signed in")
	}
	step, err := signIn(t, d, p, goodCode)
	if err != nil {
		t.Fatalf("sign-in: %v", err)
	}
	if step.Kind != driver.SignInPasteCode || step.URL != fakeLink {
		t.Fatalf("sign-in step %+v", step)
	}
	st, err = d.Status(ctx, p)
	if err != nil || !st.SignedIn || st.AccountType != fakeTier || !slices.Equal(st.Models, []string{"gemini-4-neon", "gemini-4-hydrogen"}) ||
		st.AccountEmail != fakeAccount {
		t.Fatalf("after sign-in: %+v %v", st, err)
	}

	var events []protocol.StreamEvent
	if err := d.Run(ctx, p, firmaryTurn(), func(e protocol.StreamEvent) { events = append(events, e) }); err != nil {
		t.Fatalf("turn: %v %+v", err, events)
	}
	var text strings.Builder
	for _, e := range events {
		text.WriteString(e.Text)
	}
	last := events[len(events)-1]
	if events[0].T != protocol.EvStart || text.String() != "Acme LLC has signed its engagement letter." || last.T != protocol.EvDone ||
		last.Tokens == nil || last.Tokens.Input != 12415 || last.Tokens.Output != 159 || last.Tokens.CacheRead != 8152 {
		t.Fatalf("events %+v", events)
	}
	// The status the turn refreshed keeps the Google account.
	if st, err := d.Status(ctx, p); err != nil || st.AccountEmail != fakeAccount {
		t.Fatalf("after the turn: %+v %v", st, err)
	}

	var sawNew, sawModel, sawEffort, sawMode bool
	asked := 0
	for _, m := range log() {
		if args, ok := m["args"].([]any); ok {
			env := strings.Join(toStrings(m["env"]), "\n")
			for _, banned := range []string{"SSH_CONNECTION", "AGY_ACP_FORCE_FILE_STORAGE", "GEMINI_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS", "DBUS_SESSION_BUS_ADDRESS", "FIRMARY_MCP"} {
				if strings.Contains(env, banned) {
					t.Fatalf("agy %v got %s", args, banned)
				}
			}
			if strings.Contains(env, "HOME=/home/someone") {
				t.Fatalf("agy %v got the person's own HOME", args)
			}
			for _, a := range args {
				if s := a.(string); strings.HasPrefix(s, "--") && s != "--version" && s != "--login" {
					t.Fatalf("agy run with a flag of ours: %v", args)
				}
			}
		}
		params, _ := m["params"].(map[string]any)
		switch m["request"] {
		case "initialize":
			if ci := params["clientInfo"].(map[string]any); ci["name"] != clientName || ci["title"] != clientTitle {
				t.Fatalf("clientInfo %v", ci)
			}
		case "session/new":
			meta, _ := json.Marshal(params["_meta"])
			servers, _ := json.Marshal(params["mcpServers"])
			if strings.Contains(string(meta), "append") {
				sawNew = true
				want, _ := json.Marshal(map[string]any{"antigravity": map[string]any{"systemPrompt": map[string]any{"append": prompt.Fallback(false, true)}}})
				if string(meta) != string(want) || !strings.Contains(string(servers), `"Bearer fmcp_`) || !strings.Contains(string(servers), `"name":"firmary"`) {
					t.Fatalf("session/new %s %s", meta, servers)
				}
			}
		case "session/set_mode":
			sawMode = sawMode || params["modeId"] == "default"
		case "session/set_config_option":
			sawModel = sawModel || params["configId"] == "model" && params["value"] == "gemini-4-neon"
			sawEffort = sawEffort || params["configId"] == "thought_level" && params["value"] == "xhigh"
		}
		if name, ok := m["permission"]; ok {
			asked++
			answer, _ := json.Marshal(m["answer"])
			want := map[any]string{"run_command": "deny", "mcp_firmary_lookup_client": "allow"}[name]
			if !strings.Contains(string(answer), `"optionId":"`+want+`"`) {
				t.Fatalf("permission %v answered %s", name, answer)
			}
		}
	}
	// The turn ran in agy's default mode, so agy asked before both tools rather than running them on its own.
	if !sawNew || !sawModel || !sawEffort || !sawMode || asked != 2 {
		t.Fatalf("turn setup: prompt %v model %v effort %v mode %v, %d permission requests", sawNew, sawModel, sawEffort, sawMode, asked)
	}

	if err := d.SignOut(ctx, p); err != nil {
		t.Fatal(err)
	}
	if st, err := d.Status(ctx, p); err != nil || st.SignedIn || st.AccountEmail != "" || recordedAccount(p) != "" {
		t.Fatalf("after sign-out: %+v %v", st, err)
	}
	for _, e := range events {
		if b, _ := json.Marshal(e); strings.Contains(string(b), TokenCanary) {
			t.Fatal("agy's sign-in reached an event")
		}
	}
	if strings.Contains(step.URL+step.UserCode, TokenCanary) || strings.Contains(strings.Join(st.Models, ""), TokenCanary) {
		t.Fatal("agy's sign-in reached a status or step")
	}
}

func toStrings(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

// TestStatusIsAskedOfAgyRarely: status runs before every turn and with every hello, but agy is asked at most once
// per StatusTTL (terms checklist T11); a sign-in or sign-out asks again at once.
func TestStatusIsAskedOfAgyRarely(t *testing.T) {
	ctx := context.Background()
	d, p, log := fake(t, "ok")
	now := time.Now()
	d.now = func() time.Time { return now }
	sessions := func() int {
		n := 0
		for _, m := range log() {
			if m["request"] == "session/new" {
				n++
			}
		}
		return n
	}
	if _, err := signIn(t, d, p, goodCode); err != nil {
		t.Fatal(err)
	}
	before := sessions()
	for range 5 {
		if st, err := d.Status(ctx, p); err != nil || !st.SignedIn {
			t.Fatalf("%+v %v", st, err)
		}
	}
	if sessions() != before {
		t.Fatalf("status asked agy %d times within the TTL", sessions()-before)
	}
	now = now.Add(StatusTTL)
	if _, err := d.Status(ctx, p); err != nil || sessions() != before+1 {
		t.Fatalf("after the TTL agy was asked %d times, %v", sessions()-before, err)
	}
	// Status checks at the same moment start agy once.
	d.forget(p)
	var wg sync.WaitGroup
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := d.Status(ctx, p); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if sessions() != before+2 {
		t.Fatalf("4 status checks at once asked agy %d times", sessions()-before-1)
	}
	before++
	// A status asked before another process signed in or out (ForgetAll) isn't kept.
	gen0 := d.generation(p)
	d.ForgetAll()
	d.remember(p, gen0, fakeVersion, driver.ProviderStatus{Installed: fakeVersion, SignedIn: true})
	if _, err := d.Status(ctx, p); err != nil || sessions() != before+2 {
		t.Fatalf("a status from before ForgetAll was kept: agy asked %d times, %v", sessions()-before, err)
	}
	before++
	// A status asked before a sign-out (forget) that finishes after it isn't kept.
	gen := d.generation(p)
	d.forget(p)
	d.remember(p, gen, fakeVersion, driver.ProviderStatus{Installed: fakeVersion, SignedIn: true})
	if _, err := d.Status(ctx, p); err != nil || sessions() != before+2 {
		t.Fatalf("a status from before the forget was kept: agy asked %d times, %v", sessions()-before, err)
	}
}

// TestTurnNeedsAgysAskingMode: a session agy can't put in its default mode (the one that asks before edits and
// commands) doesn't run the turn.
func TestTurnNeedsAgysAskingMode(t *testing.T) {
	d, p, log := fake(t, "no-default-mode")
	if _, err := signIn(t, d, p, goodCode); err != nil {
		t.Fatal(err)
	}
	var last protocol.StreamEvent
	err := d.Run(context.Background(), p, firmaryTurn(), func(e protocol.StreamEvent) { last = e })
	if err == nil || last.Pattern != "permission_mode_unavailable" {
		t.Fatalf("%v %+v", err, last)
	}
	for _, m := range log() {
		if m["request"] == "session/prompt" {
			t.Fatal("prompt sent in a session that doesn't ask first")
		}
	}
}

// TestTurnNeedsAgysPromptExtension: without agy offering to append a system prompt, the turn doesn't run rather than
// run without Firmary's instructions or replace agy's prompt.
func TestTurnNeedsAgysPromptExtension(t *testing.T) {
	d, p, _ := fake(t, "no-append")
	if _, err := signIn(t, d, p, goodCode); err != nil {
		t.Fatal(err)
	}
	var last protocol.StreamEvent
	err := d.Run(context.Background(), p, firmaryTurn(), func(e protocol.StreamEvent) { last = e })
	if err == nil || last.Pattern != "prompt_extension_unsupported" {
		t.Fatalf("%v %+v", err, last)
	}
}

// TestRefusalsAreNamedAndNotRetried: a quota says limit and rate_limit, a suspension is its own pattern so Firmary
// tells the person (T8); each ends the turn once, and the next status asks agy again.
func TestRefusalsAreNamedAndNotRetried(t *testing.T) {
	for mode, want := range map[string]string{"quota": "usage_limit", "suspended": "account_suspended"} {
		d, p, log := fake(t, mode)
		now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
		d.now = func() time.Time { return now }
		if _, err := signIn(t, d, p, goodCode); err != nil && mode != "suspended" {
			t.Fatal(err)
		}
		if mode == "suspended" {
			os.MkdirAll(filepath.Join(home(p), ".gemini", "antigravity-cli"), 0o700)
		}
		var events []protocol.StreamEvent
		err := d.Run(context.Background(), p, firmaryTurn(), func(e protocol.StreamEvent) { events = append(events, e) })
		last := events[len(events)-1]
		if err == nil || last.T != protocol.EvError || last.Pattern != want {
			t.Fatalf("%s: %v %+v", mode, err, events)
		}
		// agy's "Your quota will reset after 2h31m4s." is the limit's resetsAt, so Firmary holds the account till then.
		if mode == "quota" && !slices.ContainsFunc(events, func(e protocol.StreamEvent) bool {
			return e.T == protocol.EvLimit && e.ResetsAt == "2026-12-01T11:31:04Z"
		}) {
			t.Fatalf("quota without a limit event at agy's reset time: %+v", events)
		}
		prompts := 0
		for _, m := range log() {
			if m["request"] == "session/prompt" {
				prompts++
			}
		}
		if prompts > 1 {
			t.Fatalf("%s: prompt sent %d times", mode, prompts)
		}
		if mode == "suspended" {
			// Status names the suspension rather than "signed out" (T8), and doesn't ask agy again within the TTL.
			// It also names the Google account agy signed in as, so Firmary lifts the suspension only for that
			// account signing back in (G10).
			status := func() {
				st, err := d.Status(context.Background(), p)
				if f, ok := err.(*driver.Failure); !ok || f.Pattern != "account_suspended" || st.SignedIn || st.AccountEmail != fakeAccount {
					t.Fatalf("status of a suspended account: %+v %v", st, err)
				}
			}
			status()
			asked := len(log())
			status()
			if len(log()) != asked {
				t.Fatal("status asked agy again about a suspended account within the TTL")
			}
		}
	}
}

// TestOpensNoFile: the driver never opens, reads or lists a file of agy's. agy's sign-in (antigravity-oauth-token,
// acp_token.json, the keychain) stays inside agy (terms checklist T1); everything about the account comes from agy's
// own ACP answers and sign-in output. Deleting a profile after agy's own sign-out (agent.SignOutOthers) reads nothing
// either. The one file read is the Link's own record of the account agy named (recordedAccount), outside agy's HOME.
func TestOpensNoFile(t *testing.T) {
	p := driver.Profile{Dir: filepath.Join("profiles", "u", ID)}
	if rel, err := filepath.Rel(home(p), accountFile(p)); err != nil || !strings.HasPrefix(rel, "..") {
		t.Fatalf("the account record %s is inside agy's HOME", accountFile(p))
	}
	banned := map[string]bool{"os.Open": true, "os.OpenFile": true, "os.ReadFile": true, "os.ReadDir": true, "os.DirFS": true,
		"ioutil.ReadFile": true, "ioutil.ReadDir": true, "filepath.Walk": true, "filepath.WalkDir": true, "fs.ReadFile": true,
		"fs.WalkDir": true, "filepath.Glob": true}
	names, _ := filepath.Glob("*.go")
	fset := token.NewFileSet()
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		// The one read allowed: os.ReadFile(accountFile(p)), the Link's own record.
		ownRecord := map[ast.Node]bool{}
		ast.Inspect(f, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.CallExpr:
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && len(n.Args) == 1 {
					arg, _ := n.Args[0].(*ast.CallExpr)
					if id, ok := sel.X.(*ast.Ident); ok && id.Name+"."+sel.Sel.Name == "os.ReadFile" && arg != nil {
						if name, ok := arg.Fun.(*ast.Ident); ok && name.Name == "accountFile" {
							ownRecord[sel] = true
						}
					}
				}
			case *ast.SelectorExpr:
				if id, ok := n.X.(*ast.Ident); ok && !ownRecord[n] && banned[id.Name+"."+n.Sel.Name] {
					t.Errorf("%s: %s.%s reads files", fset.Position(n.Pos()), id.Name, n.Sel.Name)
				}
			case *ast.BasicLit:
				low := strings.ToLower(n.Value)
				for _, s := range []string{"oauth-token", "acp_token", "oauth_creds", "keyring", "keychain", "cloudcode-pa", "googleapis.com"} {
					if strings.Contains(low, s) {
						t.Errorf("%s: names %q", fset.Position(n.Pos()), s)
					}
				}
			}
			return true
		})
	}
}

func TestEnvKeepsAgyToTheProfile(t *testing.T) {
	env := Env([]string{"PATH=/bin", "HOME=/home/someone", "SSH_CONNECTION=x", "SSH_TTY=/dev/pts/1", "AGY_ACP_FORCE_FILE_STORAGE=1",
		"XDG_CONFIG_HOME=/x", "GOOGLE_API_KEY=k", "LC_ALL=C", "https_proxy=http://proxy"}, "/profile/home")
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "SSH_") || strings.HasPrefix(k, "AGY_") || strings.HasPrefix(k, "XDG_") || k == "GOOGLE_API_KEY" {
			t.Fatalf("passed %s", kv)
		}
	}
	if !slices.Contains(env, "HOME=/profile/home") || !slices.Contains(env, "PATH=/bin") || !slices.Contains(env, "LC_ALL=C") {
		t.Fatalf("env %v", env)
	}
}

func TestClassify(t *testing.T) {
	for text, want := range map[string]string{
		"Authentication required":                                                           "not_logged_in",
		"You have exhausted your capacity on this model.":                                   "usage_limit",
		"RESOURCE_EXHAUSTED (429)":                                                          "rate_limit",
		"Resource has been exhausted (e.g. check quota).":                                   "rate_limit",
		"This service has been disabled in this account for violation of Terms of Service.": "account_suspended",
		"This account has been suspended for a Terms of Service violation.":                 "account_suspended",
		`selected model "gemini-9" is not among the models`:                                 "model_not_available",
		"No capacity available for model":                                                   "overloaded",
		"Access blocked: this app's request is invalid":                                     "unclassified",
		"something nobody expected":                                                         "unclassified",
	} {
		if _, got := Classify(text); got != want {
			t.Errorf("%q: %s, want %s", text, got, want)
		}
	}
}

// TestNotInstalled: without agy the provider is just absent; nothing runs and nothing fails loudly.
func TestNotInstalled(t *testing.T) {
	d := New(WithBinary(filepath.Join(t.TempDir(), "agy")))
	p := driver.Profile{UserID: "u", Dir: t.TempDir()}
	if err := d.Ensure(context.Background(), driver.Pin{}); err != nil {
		t.Fatal(err)
	}
	if st, err := d.Status(context.Background(), p); err != nil || st.Installed != "" || st.SignedIn {
		t.Fatalf("%+v %v", st, err)
	}
	var last protocol.StreamEvent
	if d.Run(context.Background(), p, firmaryTurn(), func(e protocol.StreamEvent) { last = e }) == nil || last.Pattern != "provider_not_installed" {
		t.Fatalf("%+v", last)
	}
}

// TestResetsAt reads when the quota comes back from agy's own words, rounded up to the second, and nothing else.
func TestResetsAt(t *testing.T) {
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	for said, want := range map[string]string{
		// As agy 1.5.x refuses a turn once the plan's quota is used up (Google's words, passed on by agy).
		"You have exhausted your capacity on this model. Your quota will reset after 2h31m4s.": "2026-12-01T11:31:04Z",
		`{"message":"Your quota will reset after 18h3m5.25s."}`:                                "2026-12-02T03:03:06Z",
		"Your quota will reset in 45s.":                                                        "2026-12-01T09:00:45Z",
		"You have exhausted your quota on this model.":                                         "",
		"Your quota will reset in 3 hours.":                                                    "",
		"Resource has been exhausted (e.g. check quota).":                                      "",
	} {
		if got := resetsAt(said, now); got != want {
			t.Errorf("%q: %q, want %q", said, got, want)
		}
	}
}

// TestSignedInAs reads the Google account only from the line agy prints when its sign-in finishes.
func TestSignedInAs(t *testing.T) {
	for out, want := range map[string]string{
		// agy 1.5.20's `acp --login`, after the code is accepted (the link line shortened).
		"Open this link in a browser to log in with Google:\n\n  " + fakeLink + "\n\nThen paste the authorization code, or the full URL of the page you land on, and press Enter:\nSuccessfully authenticated as Person@Example.com.\n": "person@example.com",
		"Already authenticated as a@b.co.\n": "a@b.co",
		`Logged in as "a@b.co"`:              "a@b.co",
		// The prompt alone, and a refused code, name no account.
		"Open this link in a browser to log in with Google:\n\n  " + fakeLink + "\n": "",
		`login failed: oauth2: "invalid_grant" "Malformed auth code."`:               "",
		"Logged in.\n": "",
	} {
		if got := signedInAs(out); got != want {
			t.Errorf("%q: %q, want %q", out, got, want)
		}
	}
}

// TestDroppedRecordNamesNoAccount: a record that can't be deleted (the profile folder no longer writable) still
// names no account once dropped, so an earlier account's email never stands for the next one.
func TestDroppedRecordNamesNoAccount(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("folder permissions don't stop deletes on Windows")
	}
	p := driver.Profile{Dir: t.TempDir()}
	recordAccount(p, "earlier@example.com")
	os.Chmod(p.Dir, 0o500)
	defer os.Chmod(p.Dir, 0o700)
	recordAccount(p, "")
	if got := recordedAccount(p); got != "" {
		t.Fatalf("a dropped record still names %q", got)
	}
	os.Chmod(p.Dir, 0o700)
	os.WriteFile(accountFile(p), []byte("earlier@exa"), 0o600) // a write cut short
	if got := recordedAccount(p); got != "" {
		t.Fatalf("a partial record names %q", got)
	}
}

// TestSignInNamingNoAccountDropsTheOldOne: a sign-in whose output names no account leaves no earlier account's email
// standing, so Firmary never takes another account for the one it suspended.
func TestSignInNamingNoAccountDropsTheOldOne(t *testing.T) {
	d, p, _ := fake(t, "quiet-login")
	if err := makeDirs(p); err != nil {
		t.Fatal(err)
	}
	recordAccount(p, "earlier@example.com")
	if _, err := signIn(t, d, p, goodCode); err != nil {
		t.Fatal(err)
	}
	if st, err := d.Status(context.Background(), p); err != nil || !st.SignedIn || st.AccountEmail != "" {
		t.Fatalf("%+v %v", st, err)
	}
}

// TestOverlappingTurnDoesNotOverwriteSuspension: two overlapping turns capture the same generation. When one caches
// account_suspended, the other finishing later with earlier session metadata must not overwrite the cached
// suspension, while an explicit sign-in still refreshes the account state.
func TestOverlappingTurnDoesNotOverwriteSuspension(t *testing.T) {
	ctx := context.Background()
	d, p, log := fake(t, "ok")
	now := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return now }
	if _, err := signIn(t, d, p, goodCode); err != nil {
		t.Fatal(err)
	}
	gen1 := d.generation(p)
	gen2 := d.generation(p)
	// Turn 1 hits account_suspended and caches it.
	d.rememberFailure(p, gen1, fakeVersion, &driver.Failure{Class: protocol.ClassAuth, Pattern: "account_suspended"})
	// Turn 2 finishes later with pre-suspension session metadata from the same generation.
	d.remember(p, gen2, fakeVersion, driver.ProviderStatus{
		Installed: fakeVersion, SignedIn: true, AccountType: fakeTier, AccountEmail: fakeAccount,
	})
	askedBefore := len(log())
	st, err := d.Status(ctx, p)
	var f *driver.Failure
	if !errors.As(err, &f) || f.Pattern != "account_suspended" || st.SignedIn || st.AccountEmail != fakeAccount {
		t.Fatalf("status after overlapping turn = %+v, %v; want cached account_suspended", st, err)
	}
	if len(log()) != askedBefore {
		t.Fatal("status probed agy instead of keeping the cached suspension")
	}
	// An explicit sign-in still clears the suspension and refreshes status.
	if _, err := signIn(t, d, p, goodCode); err != nil {
		t.Fatalf("explicit sign-in after suspension: %v", err)
	}
	if st, err := d.Status(ctx, p); err != nil || !st.SignedIn || st.AccountEmail != fakeAccount {
		t.Fatalf("status after explicit sign-in = %+v, %v", st, err)
	}
}
