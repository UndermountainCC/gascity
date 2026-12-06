package herdr

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"net"
	"os"
	"path/filepath"
	"reflect"
	goruntime "runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// secretEnvCanaries are the credentials the session env is known to carry
// (the Dolt passwords from the city's Dolt auth, the controller's Claude OAuth
// token passed through), plus one value no shell or tmux quoting could carry
// unscathed. None may reach a herdr argv.
var secretEnvCanaries = map[string]string{
	"GC_DOLT_PASSWORD":        "dolt-canary-1f0e",
	"BEADS_DOLT_PASSWORD":     "beads-dolt-canary-2a9c",
	"CLAUDE_CODE_OAUTH_TOKEN": "sk-ant-oat01-canary-3b7d 'q\" $x #{y}",
}

// canaryEnv is secretEnvCanaries plus argv-safe entries.
func canaryEnv() map[string]string {
	env := map[string]string{"GC_RIG": "hauler", "LANG": "C.UTF-8"}
	maps.Copy(env, secretEnvCanaries)
	return env
}

// createRequest is one request the fake create socket received.
type createRequest struct {
	Method string
	Params paneCreateParams
	Raw    string // the request line as sent, for wire-shape assertions
}

// fakeCreateSocket serves herdr's socket API for the pane-creating requests a
// client sends when the session env holds a secret value. Every request is
// recorded; answer produces the reply. A connection that sends nothing (the
// serverAlive probe) is closed.
type fakeCreateSocket struct {
	mu       sync.Mutex
	requests []createRequest
	answer   func(createRequest) (json.RawMessage, *herdrError)
}

// newFakeCreateSocket starts the fake on a fresh socket and points c at it.
func newFakeCreateSocket(t *testing.T, c *client, answer func(createRequest) (json.RawMessage, *herdrError)) *fakeCreateSocket {
	t.Helper()
	sock, ln := listenFakeSocket(t)
	c.sockPath = sock
	return serveCreates(c, ln, answer)
}

// serveCreates serves the fake on ln, which must be where c dials.
func serveCreates(c *client, ln net.Listener, answer func(createRequest) (json.RawMessage, *herdrError)) *fakeCreateSocket {
	f := &fakeCreateSocket{answer: answer}
	if c.dialUnix == nil {
		c.dialUnix = dialUnix
	}
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(conn)
		}
	}()
	return f
}

// listenFakeSocket listens where a client can dial: a unix socket on a short
// path (darwin limits socket paths to ~104 bytes, too short for t.TempDir()),
// or herdr's pipe on Windows.
func listenFakeSocket(t *testing.T) (string, net.Listener) {
	t.Helper()
	dir, err := os.MkdirTemp("", "hsec")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "s.sock")
	var ln net.Listener
	if goruntime.GOOS == "windows" {
		ln, err = listenHerdrEndpoint(sock)
	} else {
		ln, err = net.Listen("unix", sock)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return sock, ln
}

func (f *fakeCreateSocket) serve(conn net.Conn) {
	defer func() { _ = conn.Close() }()
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return
	}
	var req struct {
		ID     string           `json:"id"`
		Method string           `json:"method"`
		Params paneCreateParams `json:"params"`
	}
	if err := json.Unmarshal(line, &req); err != nil {
		_, _ = conn.Write([]byte(`{"id":"","error":{"code":"invalid_request","message":"bad json"}}` + "\n"))
		return
	}
	r := createRequest{Method: req.Method, Params: req.Params, Raw: strings.TrimSpace(string(line))}
	f.mu.Lock()
	f.requests = append(f.requests, r)
	f.mu.Unlock()
	result, herr := f.answer(r)
	resp := map[string]any{"id": req.ID}
	if herr != nil {
		resp["error"] = herr
	} else {
		resp["result"] = result
	}
	b, _ := json.Marshal(resp)
	_, _ = conn.Write(append(b, '\n'))
}

func (f *fakeCreateSocket) recorded() []createRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// bridgedSecret stands in for a canary credential when bridgeCreatesToFakeCLI
// hands a socket request to a fake herdr CLI, so no fixture log ever holds one.
const bridgedSecret = "<sent-via-socket>"

// bridgeCreatesToFakeCLI serves c's pane-creating socket requests by running
// the equivalent CLI verb against c's fake herdr binary (see bridgeToFakeCLI).
func bridgeCreatesToFakeCLI(t *testing.T, c *client) *fakeCreateSocket {
	t.Helper()
	return newFakeCreateSocket(t, c, bridgeToFakeCLI(c))
}

// bridgeToFakeCLI answers a pane-creating socket request by running the
// equivalent CLI verb against c's fake herdr binary, so a fixture written for
// the CLI keeps modeling placement when the env holds a secret (every real
// session env does: GC_INSTANCE_TOKEN is never argv-safe). The fixture log
// then shows the env each create carried, as it did when creates ran the CLI;
// in production those creates go over the socket. The secretEnvCanaries
// values alone are replaced by bridgedSecret, so a test can assert no canary
// reached any herdr argv at all.
func bridgeToFakeCLI(c *client) func(createRequest) (json.RawMessage, *herdrError) {
	canary := map[string]bool{}
	for _, v := range secretEnvCanaries {
		canary[v] = true
	}
	return func(r createRequest) (json.RawMessage, *herdrError) {
		var args []string
		p := r.Params
		switch r.Method {
		case "workspace.create":
			args = []string{"workspace", "create", "--label", p.Label, "--no-focus"}
		case "tab.create":
			args = []string{"tab", "create", "--workspace", p.WorkspaceID, "--label", p.Label}
		case "pane.split":
			args = []string{"pane", "split", p.TargetPaneID, "--direction", p.Direction, "--no-focus"}
		default:
			return nil, &herdrError{Code: "invalid_request", Message: "unknown method " + r.Method}
		}
		if p.Cwd != "" {
			args = append(args, "--cwd", p.Cwd)
		}
		for _, k := range slices.Sorted(maps.Keys(p.Env)) {
			v := p.Env[k]
			if canary[v] {
				v = bridgedSecret
			}
			args = append(args, envFlag, k+"="+v)
		}
		res, err := c.run(context.Background(), args...)
		if err != nil {
			code := herdrCodeAnyShape(err)
			if code == "" {
				code = "fake_cli_error"
			}
			return nil, &herdrError{Code: code, Message: err.Error()}
		}
		return res, nil
	}
}

// createCase is one pane-creating client call and the request it must send.
type createCase struct {
	name   string
	call   func(c *client, env map[string]string) (string, error) // returns the new pane id
	method string
	want   paneCreateParams
	result string
}

func createCases() []createCase {
	return []createCase{
		{
			name: "workspace create",
			call: func(c *client, env map[string]string) (string, error) {
				_, pane, err := c.workspaceCreate(context.Background(), "rig-a", "/data/projects/x", env)
				return pane, err
			},
			method: "workspace.create",
			want:   paneCreateParams{Label: "rig-a", Cwd: "/data/projects/x"},
			result: `{"type":"workspace_created","workspace":{"workspace_id":"w1"},"tab":{"tab_id":"w1:t1"},"root_pane":{"pane_id":"w1:p1"}}`,
		},
		{
			name: "tab create",
			call: func(c *client, env map[string]string) (string, error) {
				_, pane, err := c.tabCreate(context.Background(), "w1", "agent-a", "/data/projects/x", env)
				return pane, err
			},
			method: "tab.create",
			want:   paneCreateParams{WorkspaceID: "w1", Label: "agent-a", Cwd: "/data/projects/x"},
			result: `{"type":"tab_created","tab":{"tab_id":"w1:t2"},"root_pane":{"pane_id":"w1:p1"}}`,
		},
		{
			name: "pane split",
			call: func(c *client, env map[string]string) (string, error) {
				pn, err := c.paneSplit(context.Background(), "w1:p0", "/data/projects/x", env)
				return pn.PaneID, err
			},
			method: "pane.split",
			want:   paneCreateParams{TargetPaneID: "w1:p0", Direction: "down", Cwd: "/data/projects/x", RightClick: "herdr"},
			result: `{"type":"pane_info","pane":{"pane_id":"w1:p1","tab_id":"w1:t1"}}`,
		},
	}
}

// TestCreatePaneSendsSecretEnvOverSocket is the core guard: a pane-creating
// call whose env holds a secret never runs the herdr CLI (whose argv is
// world-readable in /proc), and sends the complete env, secrets included, as
// the request's params over the session server's socket — so the pane still
// receives every value.
func TestCreatePaneSendsSecretEnvOverSocket(t *testing.T) {
	for _, tc := range createCases() {
		t.Run(tc.name, func(t *testing.T) {
			// The CLI always fails: if it ran, the call could not succeed.
			c := &client{session: "gc-test", bin: writeFakeHerdr(t, echoArgvScript)}
			sock := newFakeCreateSocket(t, c, func(createRequest) (json.RawMessage, *herdrError) {
				return json.RawMessage(tc.result), nil
			})
			env := canaryEnv()

			pane, err := tc.call(c, env)
			if err != nil {
				t.Fatalf("create with secret env: %v (the herdr CLI must not run)", err)
			}
			if pane != "w1:p1" {
				t.Errorf("pane id = %q, want w1:p1 decoded from the socket reply", pane)
			}
			reqs := sock.recorded()
			if len(reqs) != 1 {
				t.Fatalf("socket requests = %d, want 1: %+v", len(reqs), reqs)
			}
			got := reqs[0]
			if got.Method != tc.method {
				t.Errorf("method = %q, want %q", got.Method, tc.method)
			}
			want := tc.want
			want.Env = env
			if !reflect.DeepEqual(got.Params, want) {
				t.Errorf("params = %+v\nwant     %+v", got.Params, want)
			}
			// focus is sent explicitly false, as the CLI sends it.
			if !strings.Contains(got.Raw, `"focus":false`) {
				t.Errorf("request does not send focus false, as the CLI does: %s", got.Raw)
			}
		})
	}
}

// TestCreatePaneWireMatchesCLI pins the request lines to what the herdr 0.9.5
// CLI itself sends for the same verbs (captured from `herdr --session x
// <verb> ...` against a recording listener), so herdr cannot tell the two
// paths apart. Only the request id differs.
func TestCreatePaneWireMatchesCLI(t *testing.T) {
	env := map[string]string{"K": "V"}
	cliCaptured := map[string]string{
		"workspace.create": `{"method":"workspace.create","params":{"cwd":"/tmp","focus":false,"label":"L1","env":{"K":"V"}}}`,
		"tab.create":       `{"method":"tab.create","params":{"workspace_id":"w9","cwd":"/tmp","focus":false,"label":"T1","env":{"K":"V"}}}`,
		"pane.split":       `{"method":"pane.split","params":{"target_pane_id":"w9:p1","direction":"down","cwd":"/tmp","focus":false,"right_click":"herdr","env":{"K":"V"}}}`,
	}
	params := map[string]paneCreateParams{
		"workspace.create": {Label: "L1", Cwd: "/tmp", Env: env},
		"tab.create":       {WorkspaceID: "w9", Label: "T1", Cwd: "/tmp", Env: env},
		"pane.split":       {TargetPaneID: "w9:p1", Direction: "down", Cwd: "/tmp", RightClick: "herdr", Env: env},
	}
	for method, want := range cliCaptured {
		got, err := json.Marshal(sockRequest{Method: method, Params: params[method]})
		if err != nil {
			t.Fatal(err)
		}
		var gotV, wantV map[string]any
		_ = json.Unmarshal(got, &gotV)
		_ = json.Unmarshal([]byte(want), &wantV)
		delete(gotV, "id")
		if !reflect.DeepEqual(gotV, wantV) {
			t.Errorf("%s request = %s\nCLI sends   %s", method, got, want)
		}
	}
	// Without cwd or env the CLI omits both fields.
	got, _ := json.Marshal(paneCreateParams{Label: "L2"})
	if string(got) != `{"focus":false,"label":"L2"}` {
		t.Errorf("bare params = %s, want the CLI's {\"focus\":false,\"label\":\"L2\"}", got)
	}
}

// TestCreatePaneKeepsInertEnvOnCLI pins the unchanged half: an env with no
// secret value still runs the CLI with --env flags and never dials the socket.
func TestCreatePaneKeepsInertEnvOnCLI(t *testing.T) {
	for _, tc := range createCases() {
		t.Run(tc.name, func(t *testing.T) {
			c := &client{session: "gc-test", bin: writeFakeHerdr(t, echoArgvScript)}
			sock := newFakeCreateSocket(t, c, func(createRequest) (json.RawMessage, *herdrError) {
				return json.RawMessage(tc.result), nil
			})
			env := map[string]string{"GC_RIG": "hauler", "LANG": "C.UTF-8", "TERM": ""}

			_, err := tc.call(c, env)
			if err == nil {
				t.Fatal("inert env did not reach the (failing) CLI")
			}
			if !strings.Contains(err.Error(), "--env GC_RIG=hauler --env LANG=C.UTF-8") {
				t.Errorf("CLI argv lacks the sorted --env flags: %v", err)
			}
			if n := len(sock.recorded()); n != 0 {
				t.Errorf("inert env sent %d socket requests, want 0", n)
			}
		})
	}
}

// TestCreatePaneFailsClosedWithoutSocket: when the socket cannot be reached the
// call fails and the CLI — which would put the secrets in argv — never runs.
func TestCreatePaneFailsClosedWithoutSocket(t *testing.T) {
	for _, tc := range createCases() {
		t.Run(tc.name, func(t *testing.T) {
			c := newClient("gc-test", "")
			// echoArgvScript's "unexpected argument" can only come from the CLI.
			c.bin = writeFakeHerdr(t, echoArgvScript)
			c.sockPath = filepath.Join(t.TempDir(), "absent.sock")

			_, err := tc.call(c, canaryEnv())
			if err == nil {
				t.Fatal("create succeeded with no socket to send the secret env over")
			}
			for _, v := range secretEnvCanaries {
				if strings.Contains(err.Error(), v) {
					t.Errorf("error leaks a secret: %v", err)
				}
			}
			if strings.Contains(err.Error(), "unexpected argument") {
				t.Fatalf("the herdr CLI ran: the socket failure fell back to argv: %v", err)
			}
			if !strings.Contains(err.Error(), "via socket") {
				t.Errorf("error does not name the socket transport: %v", err)
			}
		})
	}
}

// TestCreatePaneSocketErrorIsTypedAndRedacted: a herdr-reported failure on the
// socket path keeps its code (callers branch on workspace_not_found and
// pane_not_found) and loses any secret herdr echoed back.
func TestCreatePaneSocketErrorIsTypedAndRedacted(t *testing.T) {
	secret := secretEnvCanaries["GC_DOLT_PASSWORD"]
	for _, tc := range createCases() {
		t.Run(tc.name, func(t *testing.T) {
			c := &client{session: "gc-test", bin: writeFakeHerdr(t, echoArgvScript)}
			newFakeCreateSocket(t, c, func(createRequest) (json.RawMessage, *herdrError) {
				return nil, &herdrError{Code: "workspace_not_found", Message: "rejected GC_DOLT_PASSWORD=" + secret}
			})
			_, err := tc.call(c, canaryEnv())
			if err == nil {
				t.Fatal("herdr error not returned")
			}
			if got := herdrCodeAnyShape(err); got != "workspace_not_found" {
				t.Errorf("herdr code = %q, want workspace_not_found: %v", got, err)
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("error leaks the echoed secret: %v", err)
			}
			if !strings.Contains(err.Error(), "GC_DOLT_PASSWORD="+redactedValue) {
				t.Errorf("echo was not redacted in place, so this test proves nothing: %v", err)
			}
		})
	}
}

// TestSockCallHonorsContext: a server that accepts and never answers cannot
// hold a create past the caller's deadline.
func TestSockCallHonorsContext(t *testing.T) {
	c := newClient("gc-test", "")
	sock, ln := listenFakeSocket(t)
	c.sockPath = sock
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			t.Cleanup(func() { _ = conn.Close() }) // hold it open, unanswered
		}
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.sockCall(ctx, "tab.create", paneCreateParams{}, nil)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("sockCall took %v past a 200ms deadline", took)
	}
}

// TestStartKeepsSecretEnvOutOfEveryHerdrArgv is the end-to-end guard: a whole
// Start, through each placement branch, puts none of the session's credentials
// in any herdr argv — not only the create verbs, but every verb Start runs
// (agent start, renames, closes, lists) — while the create request that makes
// the agent's pane carries all of them, so the agent still receives them.
func TestStartKeepsSecretEnvOutOfEveryHerdrArgv(t *testing.T) {
	for _, tc := range []struct {
		name       string
		setup      func(t *testing.T, f *fakeWorktreeHerdr) (workDir string)
		group      bool
		wantMethod string
	}{
		{
			name:       "new rig workspace",
			setup:      func(t *testing.T, _ *fakeWorktreeHerdr) string { return t.TempDir() },
			wantMethod: "workspace.create",
		},
		{
			name: "tab in rig workspace",
			setup: func(t *testing.T, f *fakeWorktreeHerdr) string {
				f.set(t, "rig_ws", "myrig")
				return t.TempDir()
			},
			wantMethod: "tab.create",
		},
		{
			name: "linked worktree workspace",
			setup: func(t *testing.T, f *fakeWorktreeHerdr) string {
				repo, wt := linkedWorktreeLayout(t)
				f.set(t, "rig_ws", "myrig")
				f.listWorktrees(t, repo, worktreeEntry{Path: wt, IsLinkedWorktree: true})
				return wt
			},
			wantMethod: "tab.create",
		},
		{
			name: "pane group split",
			setup: func(t *testing.T, f *fakeWorktreeHerdr) string {
				f.set(t, "rig_ws", "myrig")
				f.set(t, "tabs_w1", `{"result":{"tabs":[{"tab_id":"w1:t-ctl","label":"control"}]}}`)
				f.set(t, "panes_w1", `{"result":{"panes":[{"pane_id":"w1:p-a","tab_id":"w1:t-ctl","label":"a"}]}}`)
				return t.TempDir()
			},
			group:      true,
			wantMethod: "pane.split",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeWorktreeHerdr(t)
			workDir := tc.setup(t, f)
			p := newWorktreeProvider(t, f)
			sock := bridgeCreatesToFakeCLI(t, p.c)
			cfg := worktreeStartConfig(workDir)
			maps.Copy(cfg.Env, secretEnvCanaries)
			if tc.group {
				cfg.Env[envPaneGroup] = "control"
			}

			var err error
			diag := captureStderr(t, func() { err = p.start(context.Background(), worktreeSessionName, cfg) })
			if err != nil {
				t.Fatalf("start: %v\nstderr: %s", err, diag)
			}

			calls := f.calls(t)
			log := strings.Join(calls, "\n")
			if !strings.Contains(log, "agent start ") {
				t.Fatalf("Start never launched the agent, so the argv check proves nothing; log:\n%s", log)
			}
			for k, v := range secretEnvCanaries {
				if strings.Contains(log, v) {
					t.Errorf("%s reached a herdr argv; log:\n%s", k, log)
				}
				if strings.Contains(diag, v) {
					t.Errorf("%s reached Start's stderr: %s", k, diag)
				}
			}

			var agentPane *createRequest
			for _, r := range sock.recorded() {
				if r.Method == tc.wantMethod && r.Params.Env != nil {
					agentPane = &r
				}
			}
			if agentPane == nil {
				t.Fatalf("no %s with the session env went over the socket: %+v", tc.wantMethod, sock.recorded())
			}
			if !reflect.DeepEqual(agentPane.Params.Env, cfg.Env) {
				t.Errorf("agent pane env = %v\nwant the whole session env %v", agentPane.Params.Env, cfg.Env)
			}
		})
	}
}
