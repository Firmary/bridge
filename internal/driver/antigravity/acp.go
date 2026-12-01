package antigravity

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os/exec"
	"strconv"
	"sync"
)

// rpcError is a JSON-RPC error from agy. Its text is kept only to classify a failure; it is never logged or sent.
type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e *rpcError) text() string { return e.Message + " " + string(e.Data) }

// rpcMessage is one JSON-RPC 2.0 message from agy: a response (id with result or error), a notification (method
// only) or a request to the client (id and method).
type rpcMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  *rpcError       `json:"error"`
}

// errClosed: agy ended (or its output stopped making sense) before answering.
var errClosed = errors.New("agy ended before answering")

// acp is a client of `agy acp`, the Agent Client Protocol on agy's standard input and output: Google's supported way
// for another app's interface to run agy's own agent loop. One acp is one agy process.
type acp struct {
	cmd *exec.Cmd
	in  io.WriteCloser
	out *bufio.Reader

	writeMu sync.Mutex
	next    int

	// update receives each session/update notification's params; permission answers agy's
	// session/request_permission. Either may be nil.
	update     func(json.RawMessage)
	permission func(json.RawMessage) any
}

// startACP starts cmd (an `agy acp` command) with its stdin and stdout piped. stderr is the caller's.
func startACP(cmd *exec.Cmd) (*acp, error) {
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, errors.New("agy did not start")
	}
	return &acp{cmd: cmd, in: in, out: bufio.NewReaderSize(out, 64<<10)}, nil
}

// close ends agy (closing its stdin ends `agy acp`) and waits for it. The command's context kills it if it hangs.
func (c *acp) close() {
	_ = c.in.Close()
	_, _ = io.Copy(io.Discard, c.out)
	_ = c.cmd.Wait()
}

func (c *acp) write(m any) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.in.Write(append(b, '\n'))
	return err
}

// maxLine bounds one message from agy (a long answer comes as many small chunks).
const maxLine = 16 << 20

// read returns agy's next JSON-RPC message, skipping any line that isn't one.
func (c *acp) read() (rpcMessage, error) {
	for {
		line, err := c.out.ReadSlice('\n')
		if errors.Is(err, bufio.ErrBufferFull) {
			// A line longer than the buffer: gather it, within maxLine.
			full := append([]byte(nil), line...)
			for errors.Is(err, bufio.ErrBufferFull) && len(full) <= maxLine {
				line, err = c.out.ReadSlice('\n')
				full = append(full, line...)
			}
			line = full
		}
		if err != nil && len(line) == 0 || len(line) > maxLine {
			return rpcMessage{}, errClosed
		}
		var m rpcMessage
		if json.Unmarshal(line, &m) == nil && (m.ID != nil || m.Method != "") {
			return m, nil
		}
		if err != nil {
			return rpcMessage{}, errClosed
		}
	}
}

// call sends a request and reads until its answer, handling what agy sends meanwhile: session updates, permission
// requests, and any other request, which is answered as not offered here. ctx ending kills agy (its command's
// context), which ends the read.
func (c *acp) call(ctx context.Context, method string, params any) (json.RawMessage, *rpcError, error) {
	c.next++
	id := c.next
	if err := c.write(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, nil, errClosed
	}
	want := strconv.Itoa(id)
	for {
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		m, err := c.read()
		if err != nil {
			return nil, nil, err
		}
		switch {
		case m.Method == "" && string(m.ID) == want:
			if m.Error != nil {
				return nil, m.Error, nil
			}
			return m.Result, nil, nil
		case m.Method == "session/update" && m.ID == nil:
			if c.update != nil {
				c.update(m.Params)
			}
		case m.Method == "session/request_permission" && m.ID != nil && c.permission != nil:
			if c.write(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": c.permission(m.Params)}) != nil {
				return nil, nil, errClosed
			}
		case m.Method != "" && m.ID != nil:
			// The client offers agy no files, terminal or anything else of this computer.
			if c.write(map[string]any{"jsonrpc": "2.0", "id": m.ID,
				"error": map[string]any{"code": -32601, "message": "not offered by this client"}}) != nil {
				return nil, nil, errClosed
			}
		}
	}
}

// clientInfo is how the Link names itself to agy: as what it is, never another app (T3 Code sends "T3 Code").
func (d *Driver) clientInfo() map[string]any {
	return map[string]any{"name": clientName, "title": clientTitle, "version": d.clientVersion}
}

// initialize opens the ACP session protocol, telling agy the client offers no file access and no terminal, and
// reports whether agy offers to append a client's system prompt to its own
// (agentCapabilities._meta.antigravity.systemPrompt.append).
func (d *Driver) initialize(ctx context.Context, c *acp) (appendPrompt bool, err error) {
	res, rerr, err := c.call(ctx, "initialize", map[string]any{
		"protocolVersion":    1,
		"clientCapabilities": map[string]any{"fs": map[string]any{"readTextFile": false, "writeTextFile": false}, "terminal": false},
		"clientInfo":         d.clientInfo(),
	})
	if err != nil {
		return false, err
	}
	if rerr != nil {
		return false, errors.New("agy refused initialize")
	}
	var r struct {
		AgentCapabilities struct {
			Meta struct {
				Antigravity struct {
					SystemPrompt struct {
						Append bool `json:"append"`
					} `json:"systemPrompt"`
				} `json:"antigravity"`
			} `json:"_meta"`
		} `json:"agentCapabilities"`
	}
	if json.Unmarshal(res, &r) != nil {
		return false, errors.New("agy's initialize answer is unreadable")
	}
	return r.AgentCapabilities.Meta.Antigravity.SystemPrompt.Append, nil
}

// session is what agy's session/new answers, as far as the Link reads it.
type session struct {
	ID     string
	Tier   string   // the plan agy reports (_meta.antigravity.tier.id), if it looks like a machine name
	Models []string // the model ids agy offers this account: its model option's values, else its listed ids
	// modelOption and effortOption are the session's own config options for the model and thinking level.
	modelOption, effortOption *configOption
	// available are the ids session/set_model takes (models.availableModels).
	available map[string]bool
	// mode is the session's current mode (modes.currentModeId); modes are the ones it offers.
	mode  string
	modes map[string]bool
}

type configOption struct {
	ID       string `json:"id"`
	Category string `json:"category"`
	Options  []struct {
		Value string `json:"value"`
	} `json:"options"`
}

func (o *configOption) offers(v string) bool {
	if o == nil {
		return false
	}
	for _, x := range o.Options {
		if x.Value == v {
			return true
		}
	}
	return false
}

// parseSession reads session/new's answer: the session id, the plan agy names, the models it offers and its config
// options.
func parseSession(res json.RawMessage) (session, bool) {
	var r struct {
		SessionID string `json:"sessionId"`
		Models    struct {
			Available []struct {
				ModelID string `json:"modelId"`
			} `json:"availableModels"`
		} `json:"models"`
		Modes struct {
			Current   string `json:"currentModeId"`
			Available []struct {
				ID string `json:"id"`
			} `json:"availableModes"`
		} `json:"modes"`
		ConfigOptions []configOption `json:"configOptions"`
		Meta          struct {
			Antigravity struct {
				Tier struct {
					ID string `json:"id"`
				} `json:"tier"`
			} `json:"antigravity"`
		} `json:"_meta"`
	}
	if json.Unmarshal(res, &r) != nil || r.SessionID == "" {
		return session{}, false
	}
	s := session{ID: r.SessionID, available: map[string]bool{}, mode: r.Modes.Current, modes: map[string]bool{}}
	for _, m := range r.Models.Available {
		s.available[m.ModelID] = true
	}
	for _, m := range r.Modes.Available {
		s.modes[m.ID] = true
	}
	if machineNameRe.MatchString(r.Meta.Antigravity.Tier.ID) {
		s.Tier = r.Meta.Antigravity.Tier.ID
	}
	seen := map[string]bool{}
	add := func(id string) {
		if ModelRe.MatchString(id) && !seen[id] {
			seen[id] = true
			s.Models = append(s.Models, id)
		}
	}
	for i := range r.ConfigOptions {
		o := &r.ConfigOptions[i]
		switch {
		case o.Category == "model" || o.ID == "model":
			s.modelOption = o
			for _, v := range o.Options {
				add(v.Value)
			}
		case o.Category == "thought_level" || o.ID == "thought_level":
			s.effortOption = o
		}
	}
	if len(s.Models) == 0 {
		// No model option: the ids agy lists, each with its thinking level in it (gemini-4-neon-high).
		for _, m := range r.Models.Available {
			add(m.ModelID)
		}
	}
	return s, true
}
