//go:build unix

package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestBdInitPinnedPassesNonRootServerUser pins the Dolt user that op_init's
// server-mode `bd init` connects as.
//
// run_bd_pinned exports BEADS_DOLT_SERVER_USER and BEADS_DOLT_PASSWORD, but
// bd init (beads v1.3.4) builds its store config from the --server-user flag
// alone and then defaults an empty user to root (internal/storage/dolt
// store.go applyConfigDefaults), while it still takes the password from
// BEADS_DOLT_PASSWORD. A city configured for a non-root Dolt user therefore
// had init log in as root with that user's password, and the server refused
// it with Error 1045. Both init wrappers must name the user on the command
// line. Root stays implicit: it is bd's own default, and passing it would
// newly persist dolt_server_user in every default city's metadata.json.
func TestBdInitPinnedPassesNonRootServerUser(t *testing.T) {
	t.Parallel()

	src := readGCBeadsBdScript(t)
	runBdPinned := extractShellFunction(t, src, "run_bd_pinned")
	initPinned := extractShellFunction(t, src, "run_bd_init_pinned")
	initVerifiedEmpty := extractShellFunction(t, src, "run_bd_init_pinned_over_verified_empty")

	calls := []struct {
		name  string
		call  string
		force bool
	}{
		{"pinned", `run_bd_init_pinned "$1" k8 bd_k8spilot 10.42.3.1 ""`, false},
		{"pinned_force", `run_bd_init_pinned "$1" k8 bd_k8spilot 10.42.3.1 true`, true},
		{"verified_empty", `run_bd_init_pinned_over_verified_empty "$1" k8 bd_k8spilot 10.42.3.1`, false},
	}
	users := []struct {
		user     string
		wantFlag bool
	}{
		{"pilot", true},
		{"root", false},
	}

	for _, c := range calls {
		for _, u := range users {
			t.Run(c.name+"_"+u.user, func(t *testing.T) {
				binDir := t.TempDir()
				scopeDir := t.TempDir()
				if err := os.MkdirAll(filepath.Join(scopeDir, ".beads"), 0o755); err != nil {
					t.Fatalf("mkdir .beads: %v", err)
				}
				argvFile := filepath.Join(t.TempDir(), "argv")
				fakeBd := filepath.Join(binDir, "fake-bd")
				writeExecutable(t, fakeBd, "#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$ARGV_FILE\"\n")

				script := "connect_host() { printf '10.42.3.1'; }\n" +
					"trace_bd_argv() { :; }\n" +
					"dump_bd_init_forensics() { :; }\n" +
					"die() { echo \"die: $*\" >&2; exit 1; }\n" +
					runBdPinned + "\n" +
					initPinned + "\n" +
					initVerifiedEmpty + "\n" +
					"DOLT_USER='" + u.user + "'\n" +
					"DOLT_PASSWORD='secret'\n" +
					"export BD_BIN='" + fakeBd + "' ARGV_FILE='" + argvFile + "'\n" +
					c.call + "\n"

				if err := runGCBeadsBdSnippet(t, script, binDir, scopeDir); err != nil {
					t.Fatalf("%s as %s: %v", c.name, u.user, err)
				}
				raw, err := os.ReadFile(argvFile)
				if err != nil {
					t.Fatalf("fake bd never ran: %v", err)
				}
				argv := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")

				if argv[0] != "init" {
					t.Fatalf("argv = %q, want a bd init", argv)
				}
				if got := slices.Contains(argv, "--force"); got != c.force {
					t.Fatalf("argv = %q: --force present = %v, want %v", argv, got, c.force)
				}
				i := slices.Index(argv, "--server-user")
				switch {
				case u.wantFlag && (i < 0 || i+1 >= len(argv) || argv[i+1] != u.user):
					t.Fatalf("argv = %q, want --server-user %s: without it bd init logs in as root with %s's password", argv, u.user, u.user)
				case !u.wantFlag && i >= 0:
					t.Fatalf("argv = %q, want no --server-user for root, bd's own default", argv)
				}
			})
		}
	}
}
