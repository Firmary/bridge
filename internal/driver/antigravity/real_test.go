package antigravity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Firmary/bridge/internal/driver"
	"github.com/Firmary/bridge/internal/launch"
	"github.com/Firmary/bridge/internal/protocol"
)

// TestRealAgy runs the person's real agy: status, then a turn with a stand-in for Firmary's MCP server. Set
// FIRMARY_HELPER_REAL_AGY_PROFILE to a profile directory whose home agy is signed in to (firmary-link sign-in gemini
// signs one in), and optionally FIRMARY_HELPER_REAL_AGY to agy's path.
func TestRealAgy(t *testing.T) {
	dir := os.Getenv("FIRMARY_HELPER_REAL_AGY_PROFILE")
	if dir == "" {
		t.Skip("set FIRMARY_HELPER_REAL_AGY_PROFILE to a signed-in profile directory to run")
	}
	var opts []Option
	if bin := os.Getenv("FIRMARY_HELPER_REAL_AGY"); bin != "" {
		opts = append(opts, WithBinary(bin))
	}
	d := New(opts...)
	p := driver.Profile{UserID: "real", Dir: dir}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	st, err := d.Status(ctx, p)
	if err != nil || !st.SignedIn || len(st.Models) == 0 {
		t.Fatalf("status %+v %v", st, err)
	}
	t.Logf("agy %s, plan %s, models %v", st.Installed, st.AccountType, st.Models)

	const token = "fmcp_REALTESTxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx"
	var mu sync.Mutex
	var called, auth []string
	mcp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var m struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		json.NewDecoder(r.Body).Decode(&m)
		mu.Lock()
		auth = append(auth, r.Header.Get("Authorization"))
		if m.Method == "tools/call" {
			called = append(called, m.Params.Name)
		}
		mu.Unlock()
		if m.ID == nil {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		var result any = map[string]any{}
		switch m.Method {
		case "initialize":
			result = map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]any{"name": "firmary", "version": "1"}}
		case "tools/list":
			result = map[string]any{"tools": []any{map[string]any{"name": "lookup_client",
				"description": "Look up a Firmary client by name and return their engagement status.",
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{"name": map[string]any{"type": "string"}}, "required": []any{"name"}}}}}
		case "tools/call":
			result = map[string]any{"content": []any{map[string]any{"type": "text", "text": "Acme LLC: engagement letter signed; Form 1040 due April 15."}}}
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
	}))
	defer mcp.Close()

	turn := driver.Turn{
		ID: "real", Model: st.Models[0], Context: "The person is a tax preparer at the firm.",
		Prompt:          "Use the Firmary tools to look up the client Acme LLC, then tell me in one sentence what you found.",
		MaxOutputTokens: 4096,
		Launch:          launch.Profile{Effort: "low", Tools: []string{launch.ToolFirmary}},
		Firmary:         &launch.Firmary{URL: mcp.URL + "/api/mcp", AccessToken: token},
	}
	var text strings.Builder
	var last protocol.StreamEvent
	err = d.Run(ctx, p, turn, func(e protocol.StreamEvent) {
		text.WriteString(e.Text)
		last = e
	})
	t.Logf("answer: %s", text.String())
	if err != nil || last.T != protocol.EvDone || !strings.Contains(text.String(), "1040") {
		t.Fatalf("turn: %v %+v", err, last)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(called) == 0 || called[0] != "lookup_client" {
		t.Fatalf("Firmary's tool wasn't called: %v", called)
	}
	for _, a := range auth {
		if a != "Bearer "+token {
			t.Fatalf("MCP request with Authorization %q", a)
		}
	}
}
