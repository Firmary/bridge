package antigravity

import (
	"bufio"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The fake agy: this test binary run again with FAKE_AGY set, standing in for Google's agy as the real one behaved
// over ACP (recorded with agy 1.5.20 on 2026-12-01: initialize, session/new with _meta.antigravity.tier, model and
// thought_level options, permission requests, chunks and usage). It keeps its "sign-in" in HOME, as agy does on a
// computer without a keychain, and writes what it was given to FAKE_AGY_LOG, one JSON object a line.

const (
	fakeVersion = "1.5.20"
	// TokenCanary is the fake sign-in's content. It must never leave the fake: not in an event, a status, a sign-in
	// step or a log.
	TokenCanary = "AGY_TOKEN_CANARY_3c91"
	fakeLink    = "https://accounts.google.com/o/oauth2/auth?access_type=offline&client_id=stand-in.apps.googleusercontent.com&state=s1"
	fakeTier    = "g1-pro-tier"
	fakeAccount = "person@example.com"
	goodCode    = "4/0AVGood-c0de"
)

func TestMain(m *testing.M) {
	if mode := os.Getenv("FAKE_AGY"); mode != "" {
		os.Exit(fakeAgy(mode, os.Args[1:]))
	}
	os.Exit(m.Run())
}

// fakeSignIn is where the fake keeps its sign-in, under HOME.
func fakeSignIn() string {
	return filepath.Join(os.Getenv("HOME"), ".gemini", "antigravity-cli", "antigravity-oauth-token")
}

func fakeLog(v map[string]any) {
	f, err := os.OpenFile(os.Getenv("FAKE_AGY_LOG"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	b, _ := json.Marshal(v)
	f.Write(append(b, '\n'))
}

func fakeAgy(mode string, args []string) int {
	fakeLog(map[string]any{"args": args, "env": os.Environ(), "cwd": must(os.Getwd())})
	switch {
	case len(args) == 1 && args[0] == "--version":
		fmt.Println(fakeVersion)
		return 0
	case len(args) == 2 && args[0] == "acp" && args[1] == "--login":
		fmt.Println("Open this link in a browser to log in with Google:")
		fmt.Println()
		fmt.Println("  " + fakeLink)
		fmt.Println()
		fmt.Println("Then paste the authorization code, or the full URL of the page you land on, and press Enter:")
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		if strings.TrimSpace(line) != goodCode {
			fmt.Fprintln(os.Stderr, `login failed: oauth2: "invalid_grant" "Malformed auth code."`)
			return 1
		}
		os.MkdirAll(filepath.Dir(fakeSignIn()), 0o700)
		os.WriteFile(fakeSignIn(), []byte(`{"token":{"access_token":"`+TokenCanary+`"}}`), 0o600)
		if mode != "quiet-login" {
			// agy 1.5.20's words once the code is accepted.
			fmt.Println("Successfully authenticated as Person@Example.com.")
		}
		return 0
	case len(args) == 1 && args[0] == "acp":
		return fakeACP(mode)
	}
	return 2
}

func must(s string, _ error) string { return s }

func fakeACP(mode string) int {
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 0, 1<<20), 16<<20)
	out := json.NewEncoder(os.Stdout)
	send := func(m map[string]any) { m["jsonrpc"] = "2.0"; out.Encode(m) }
	read := func() map[string]any {
		if !in.Scan() {
			return nil
		}
		var m map[string]any
		json.Unmarshal(in.Bytes(), &m)
		return m
	}
	session := "5df39d10-6cb7-48da-a87d-893e06716202"
	// Sessions start in Auto, as agy's do since 1.5.7; in Auto the fake, like agy, runs its tools without asking.
	current := "auto"
	update := func(u map[string]any) {
		send(map[string]any{"method": "session/update", "params": map[string]any{"sessionId": session, "update": u}})
	}
	for {
		m := read()
		if m == nil {
			return 0
		}
		fakeLog(map[string]any{"request": m["method"], "params": m["params"]})
		id := m["id"]
		switch m["method"] {
		case "initialize":
			meta := map[string]any{"antigravity": map[string]any{"tier": true, "systemPrompt": map[string]any{"append": mode != "no-append"}}}
			send(map[string]any{"id": id, "result": map[string]any{"protocolVersion": 1,
				"agentCapabilities": map[string]any{"_meta": meta}, "agentInfo": map[string]any{"name": "Antigravity ACP Server", "version": fakeVersion}}})
		case "session/new":
			if _, err := os.Stat(fakeSignIn()); err != nil {
				send(map[string]any{"id": id, "error": map[string]any{"code": -32000, "message": "Authentication required"}})
				continue
			}
			if mode == "suspended" {
				send(map[string]any{"id": id, "error": map[string]any{"code": -32000, "message": "This account has been suspended for a Terms of Service violation."}})
				continue
			}
			modes := []any{map[string]any{"id": "default"}, map[string]any{"id": "accept-edits"}, map[string]any{"id": "plan"}, map[string]any{"id": "auto"}}
			if mode == "no-default-mode" {
				modes = modes[1:]
			}
			send(map[string]any{"id": id, "result": map[string]any{
				"sessionId": session,
				"modes":     map[string]any{"currentModeId": current, "availableModes": modes},
				"models": map[string]any{"availableModels": []any{
					map[string]any{"modelId": "gemini-4-neon-high"}, map[string]any{"modelId": "gemini-4-hydrogen-high"}}},
				"configOptions": []any{
					map[string]any{"id": "model", "category": "model", "options": []any{map[string]any{"value": "gemini-4-neon"}, map[string]any{"value": "gemini-4-hydrogen"}}},
					map[string]any{"id": "thought_level", "category": "thought_level", "options": []any{
						map[string]any{"value": "low"}, map[string]any{"value": "medium"}, map[string]any{"value": "high"}, map[string]any{"value": "xhigh"}}},
				},
				"_meta": map[string]any{"antigravity": map[string]any{"tier": map[string]any{"name": "Google AI Pro", "id": fakeTier}}},
			}})
		case "session/set_config_option", "session/set_model":
			send(map[string]any{"id": id, "result": map[string]any{}})
		case "session/set_mode":
			current, _ = m["params"].(map[string]any)["modeId"].(string)
			send(map[string]any{"id": id, "result": map[string]any{}})
		case "logout":
			os.Remove(fakeSignIn())
			send(map[string]any{"id": id, "result": map[string]any{}})
		case "session/prompt":
			if mode == "quota" {
				send(map[string]any{"id": id, "error": map[string]any{"code": -32000, "message": "You have exhausted your capacity on this model. Your quota will reset after 2h31m4s."}})
				continue
			}
			update(map[string]any{"sessionUpdate": "available_commands_update", "availableCommands": []any{}})
			// agy's own tool, which runs on the computer: it asks first.
			ask := func(n int, name string) {
				if current != "default" {
					fakeLog(map[string]any{"permission": name, "answer": "ran without asking in " + current})
					return
				}
				send(map[string]any{"id": 1000 + n, "method": "session/request_permission", "params": map[string]any{
					"sessionId": session,
					"toolCall":  map[string]any{"name": name, "title": "Run " + name, "status": "pending"},
					"options":   []any{map[string]any{"optionId": "allow", "kind": "allow_once"}, map[string]any{"optionId": "deny", "kind": "reject_once"}},
				}})
				answer := read()
				fakeLog(map[string]any{"permission": name, "answer": answer["result"]})
			}
			ask(1, "run_command")
			ask(2, "mcp_firmary_lookup_client")
			update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": "Acme LLC has signed"}})
			update(map[string]any{"sessionUpdate": "agent_message_chunk", "content": map[string]any{"type": "text", "text": " its engagement letter."}})
			send(map[string]any{"id": id, "result": map[string]any{"stopReason": "end_turn", "usage": map[string]any{
				"inputTokens": 12415, "outputTokens": 159, "cachedReadTokens": 8152, "cachedWriteTokens": 0, "thoughtTokens": 99, "totalTokens": 20726}}})
		default:
			if id != nil {
				send(map[string]any{"id": id, "error": map[string]any{"code": -32601, "message": "Method not found"}})
			}
		}
	}
}
