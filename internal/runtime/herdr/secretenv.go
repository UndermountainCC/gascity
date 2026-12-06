package herdr

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// A herdr pane gets its environment when it is created: `workspace create`,
// `tab create` and `pane split` each take `--env KEY=VALUE`. As CLI arguments
// those values sit in /proc/<pid>/cmdline of the herdr client process (and of
// any wrapper script in front of it), which every local user can read. A
// session environment routinely carries credentials — GC_INSTANCE_TOKEN
// always, and CLAUDE_CODE_OAUTH_TOKEN or a Dolt password when the controller
// has one.
//
// herdr's CLI is a thin wrapper over its local JSON socket API, and the
// request each of these verbs sends carries the environment as a JSON object
// (`params.env`). So when the environment holds any value that may not travel
// in argv (see [runtime.ArgvSecretEnvValue]), this client sends that same
// request itself over the session server's socket instead of exec'ing the
// CLI. The socket is 0600 inside the user's herdr config directory, the
// request never touches a command line or a file, and the pane receives a
// byte-identical environment. An environment with no secret value keeps the
// CLI path unchanged.
//
// It fails closed: a socket failure is returned, never retried through the
// CLI, because the CLI fallback is exactly the leak this closes.

// sockCreateTimeout bounds one pane-creating socket request when the caller's
// context carries no sooner deadline. Creating a workspace, tab or pane
// answers in milliseconds; the bound only bites on a wedged server, which
// would otherwise hold Start (and the placement lock it runs under) forever.
const sockCreateTimeout = 30 * time.Second

// paneCreateParams is the params object of herdr's pane-creating requests
// (workspace.create, tab.create, pane.split), with exactly the fields the
// herdr CLI sends for each verb as gc invokes it (captured from herdr 0.9.5,
// API protocol 22). Optional fields are omitted when empty, as the CLI omits
// them; focus is always sent false, as `--no-focus` (and tab create's
// default) sends it.
type paneCreateParams struct {
	WorkspaceID  string            `json:"workspace_id,omitempty"`
	TargetPaneID string            `json:"target_pane_id,omitempty"`
	Direction    string            `json:"direction,omitempty"`
	Cwd          string            `json:"cwd,omitempty"`
	Focus        bool              `json:"focus"`
	Label        string            `json:"label,omitempty"`
	RightClick   string            `json:"right_click,omitempty"`
	Env          map[string]string `json:"env,omitempty"`
}

// createPane issues one pane-creating request and returns its result payload.
// cli is the equivalent CLI argv without any `--env` flags; it runs, with
// `--env` flags appended, only when params.Env carries no secret value.
// Otherwise the request goes over the socket (see the comment above).
func (c *client) createPane(ctx context.Context, method string, cli []string, params paneCreateParams) (json.RawMessage, error) {
	if !runtime.EnvHasArgvSecrets(params.Env) {
		for _, k := range slices.Sorted(maps.Keys(params.Env)) {
			cli = append(cli, envFlag, k+"="+params.Env[k])
		}
		return c.run(ctx, cli...)
	}
	return c.sockCall(ctx, method, params, secretEnvValues(params.Env))
}

// secretEnvValues returns the values in env that may not travel in argv: the
// set an error from a request carrying env has to be scrubbed of.
func secretEnvValues(env map[string]string) []string {
	_, secret := runtime.SplitEnvByArgvSafety(env)
	values := make([]string, 0, len(secret))
	for _, v := range secret {
		values = append(values, v)
	}
	return values
}

// sockCall sends one request over a dedicated connection to the session
// server's socket (the server answers one request per connection) and returns
// the result payload. The request runs under ctx, bounded by
// sockCreateTimeout. A herdr-reported failure comes back as a *herdrError,
// as from run, so herdrErrorCode and herdrCodeAnyShape match it; its message
// is scrubbed of secrets, because herdr echoes offending operands back.
// Nothing in the returned error renders params.
func (c *client) sockCall(ctx context.Context, method string, params any, secrets []string) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, sockCreateTimeout)
	defer cancel()
	conn, err := c.dialSocket(ctx)
	if err != nil {
		return nil, fmt.Errorf("herdr %s via socket: %w", method, err)
	}
	defer func() { _ = conn.Close() }()
	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	// A cancellation without a deadline still has to unblock the read.
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
	defer stop()

	if err := sockSend(conn, "gc-create-", method, params); err != nil {
		return nil, fmt.Errorf("herdr %s via socket: %w", method, sockErr(ctx, err))
	}
	line, err := bufio.NewReader(conn).ReadBytes('\n')
	if err != nil {
		return nil, fmt.Errorf("herdr %s via socket: %w", method, sockErr(ctx, err))
	}
	var env envelope
	if err := json.Unmarshal(line, &env); err != nil {
		// As in run: a decode error carries an offset and type names, not
		// the response text, so there is nothing in it to scrub.
		return nil, fmt.Errorf("herdr %s via socket: decode response: %w", method, err)
	}
	if env.Error != nil {
		return nil, fmt.Errorf("herdr %s via socket: %w", method, env.Error.redacted(secrets))
	}
	return env.Result, nil
}

// sockErr prefers the context's own error once it has ended: the connection
// error it caused (a timeout on the forced deadline) says nothing about why.
// The connection carries the context's deadline, so it can time out a moment
// before the context's own timer marks it done; a connection timeout at or
// past that deadline is the context's deadline too.
func sockErr(ctx context.Context, err error) error {
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if deadline, ok := ctx.Deadline(); ok && errors.Is(err, os.ErrDeadlineExceeded) && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return err
}
