//go:build unix

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestGcBeadsBdInitVerifiedEmptyStoreKeepsStubProjectID pins the project
// identity op_init leaves on a scope after a plain bd init over a
// verified-empty store.
//
// gc init --dolt-host writes .beads/identity.toml and stamps the same id into
// the metadata.json stub. On the first gc start over an empty external
// database, op_init sets that stub aside and runs a plain bd init, and bd
// (v1.3.4), seeing no local id and a database with no _project_id, mints a
// fresh UUID into metadata.json and metadata._project_id.
// ensure_project_identity then compared that UUID with identity.toml and died
// with PROJECT IDENTITY MISMATCH, so a fresh external city could never start.
// `bd init --force` keeps the stub's id; the plain init has to end the same way.
//
// The guard stays: only an id this init provably minted is replaced. A
// database that already carried a _project_id (bd adopted it), or one whose
// identity could not be read, keeps what bd recorded, and the forced path is
// never touched.
func TestGcBeadsBdInitVerifiedEmptyStoreKeepsStubProjectID(t *testing.T) {
	const minted = "146bd3d1-66e4-4e10-8056-571fd92ce0f9"
	cases := []struct {
		name string
		// stubProjectID is the project_id gc pre-seeded in metadata.json; ""
		// writes a stub without one, as a managed local city's has.
		stubProjectID string
		// metadataTableAnswer is the fake server's answer to "does the database
		// have a metadata table" before init: "0", "1", or "fail".
		metadataTableAnswer string
		// projectIDRowsAnswer answers the _project_id row count when the
		// metadata table exists.
		projectIDRowsAnswer string
		// tablesUndetermined makes the bd-table count unreadable, so op_init
		// takes the forced reinit instead of the verified-empty plain init.
		tablesUndetermined bool
		// bdWritesProjectID is the project_id the fake bd init records.
		bdWritesProjectID string
		wantProjectID     string
		wantRestamp       bool
		wantProbe         bool
		wantForce         bool
	}{
		{
			name:                "empty_database_keeps_canonical_id",
			stubProjectID:       "k8spilot",
			metadataTableAnswer: "0",
			bdWritesProjectID:   minted,
			wantProjectID:       "k8spilot",
			wantRestamp:         true,
			wantProbe:           true,
		},
		{
			name:                "empty_metadata_table_keeps_canonical_id",
			stubProjectID:       "k8spilot",
			metadataTableAnswer: "1",
			projectIDRowsAnswer: "0",
			bdWritesProjectID:   minted,
			wantProjectID:       "k8spilot",
			wantRestamp:         true,
			wantProbe:           true,
		},
		{
			name:                "database_already_carrying_an_id_keeps_it",
			stubProjectID:       "k8spilot",
			metadataTableAnswer: "1",
			projectIDRowsAnswer: "1",
			bdWritesProjectID:   "provisioned-id",
			wantProjectID:       "provisioned-id",
			wantProbe:           true,
		},
		{
			name:                "unreadable_identity_keeps_what_bd_recorded",
			stubProjectID:       "k8spilot",
			metadataTableAnswer: "fail",
			bdWritesProjectID:   minted,
			wantProjectID:       minted,
			wantProbe:           true,
		},
		{
			name:                "stub_without_project_id_keeps_bd_id",
			metadataTableAnswer: "0",
			bdWritesProjectID:   minted,
			wantProjectID:       minted,
		},
		{
			name:                "forced_reinit_path_is_untouched",
			stubProjectID:       "k8spilot",
			metadataTableAnswer: "0",
			tablesUndetermined:  true,
			bdWritesProjectID:   "k8spilot",
			wantProjectID:       "k8spilot",
			wantForce:           true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cityPath := t.TempDir()
			if err := os.MkdirAll(filepath.Join(cityPath, ".gc"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(cityPath, ".beads"), 0o700); err != nil {
				t.Fatal(err)
			}
			stub := map[string]string{
				"database": "dolt", "backend": "dolt", "dolt_mode": "server", "dolt_database": "hq",
			}
			if tc.stubProjectID != "" {
				stub["project_id"] = tc.stubProjectID
			}
			stubJSON, err := json.Marshal(stub)
			if err != nil {
				t.Fatal(err)
			}
			metadataPath := filepath.Join(cityPath, ".beads", "metadata.json")
			if err := os.WriteFile(metadataPath, stubJSON, 0o644); err != nil {
				t.Fatal(err)
			}

			materializeBuiltinPacksForTest(t, cityPath)
			script := gcBeadsBdScriptPath(cityPath)

			binDir := filepath.Join(t.TempDir(), "bin")
			if err := os.MkdirAll(binDir, 0o755); err != nil {
				t.Fatal(err)
			}
			writeExecutable(t, filepath.Join(binDir, "sleep"), "#!/bin/sh\nexit 0\n")

			// The fake bd init records its argv and writes metadata.json the
			// way bd does, with the project_id this case says bd chose, then
			// flips readyMarker so the schema probe starts succeeding.
			stateFile := filepath.Join(t.TempDir(), "bd-init-state")
			readyMarker := filepath.Join(t.TempDir(), "config-ready")
			writeExecutable(t, filepath.Join(binDir, "bd"), fmt.Sprintf(`#!/bin/sh
set -eu
case "${1:-}" in
  init)
    printf 'args=%%s\n' "$*" >> %q
    cat > "$BEADS_DIR/metadata.json" <<'JSON'
{
  "database": "dolt",
  "backend": "dolt",
  "dolt_mode": "server",
  "dolt_database": "hq",
  "project_id": "%s"
}
JSON
    touch %q
    exit 0
    ;;
  *)
    exit 0
    ;;
esac
`, stateFile, tc.bdWritesProjectID, readyMarker))

			// The fake server logs every query. The UPDATE answers one changed
			// row, as Dolt's tabular output prints ROW_COUNT().
			queryLog := filepath.Join(t.TempDir(), "queries")
			tablesAnswer := "printf 'cnt\\n0\\n'"
			if tc.tablesUndetermined {
				tablesAnswer = ":"
			}
			// The probe goes through server_sql, so these two answer in dolt's
			// default tabular output, not CSV.
			metadataTableAnswer := tabularCount(tc.metadataTableAnswer)
			if tc.metadataTableAnswer == "fail" {
				metadataTableAnswer = "echo 'connection reset' >&2; exit 1"
			}
			writeExecutable(t, filepath.Join(binDir, "dolt"), fmt.Sprintf(`#!/bin/sh
set -eu
query=""
prev=""
for arg in "$@"; do
  if [ "$prev" = "-q" ]; then
    query="$arg"
    break
  fi
  prev="$arg"
done
printf '%%s\n' "$query" >> %q
case "$query" in
  *"UPDATE metadata"*)
    printf '+---------+\n| changed |\n+---------+\n| 1       |\n+---------+\n'
    exit 0
    ;;
  *"table_name = 'metadata'"*)
    %s
    exit 0
    ;;
  *"metadata WHERE"*"_project_id"*)
    %s
    exit 0
    ;;
  *"'issues'"*)
    %s
    exit 0
    ;;
  *"information_schema.tables"*"schema_migrations"*)
    printf 'cnt\n0\n'
    exit 0
    ;;
  *"schema_migrations"*)
    printf 'cur\n0\n'
    exit 0
    ;;
  *"FROM config"*)
    if [ -f %q ]; then
      printf 'cnt\n1\n'
      exit 0
    fi
    echo "table not found: config" >&2
    exit 1
    ;;
  *)
    exit 0
    ;;
esac
`, queryLog, metadataTableAnswer, tabularCount(tc.projectIDRowsAnswer), tablesAnswer, readyMarker))

			stdout, stderr, err := runGCBeadsBdCommand(t, sanitizedBaseEnv(append(gcBeadsBdTestHomeEnv(t),
				"GC_CITY_PATH="+cityPath,
				"GC_DOLT_INIT_LOCK_DIR="+t.TempDir(),
				"PATH="+strings.Join([]string{binDir, os.Getenv("PATH")}, string(os.PathListSeparator)),
			)...), script, "init", cityPath, "gc", "hq")
			out := stdout + stderr
			if err != nil {
				t.Fatalf("init failed: %v\n%s", err, out)
			}

			stateData, err := os.ReadFile(stateFile)
			if err != nil {
				t.Fatalf("fake bd init never ran: %v\n%s", err, out)
			}
			if got := strings.Contains(string(stateData), "--force"); got != tc.wantForce {
				t.Fatalf("bd init --force = %v, want %v (wrong init path for this case):\n%s", got, tc.wantForce, stateData)
			}

			raw, err := os.ReadFile(metadataPath)
			if err != nil {
				t.Fatalf("read metadata.json: %v", err)
			}
			var meta map[string]any
			if err := json.Unmarshal(raw, &meta); err != nil {
				t.Fatalf("metadata.json is not valid JSON after init: %v\n%s", err, raw)
			}
			if got := meta["project_id"]; got != tc.wantProjectID {
				t.Fatalf("metadata.json project_id = %v, want %q\n%s\noutput:\n%s", got, tc.wantProjectID, raw, out)
			}
			if got := meta["dolt_database"]; got != "hq" {
				t.Fatalf("metadata.json dolt_database = %v, want hq: the rewrite must change project_id only\n%s", got, raw)
			}

			queries, err := os.ReadFile(queryLog)
			if err != nil {
				t.Fatalf("read query log: %v", err)
			}
			var updates []string
			probed := false
			committed := false
			for _, q := range strings.Split(string(queries), "\n") {
				switch {
				case strings.Contains(q, "UPDATE metadata"):
					updates = append(updates, q)
				case strings.Contains(q, "table_name = 'metadata'"):
					probed = true
				case strings.Contains(q, "DOLT_ADD('metadata')"):
					committed = true
				}
			}
			if probed != tc.wantProbe {
				t.Fatalf("pre-init _project_id probe ran = %v, want %v\nqueries:\n%s", probed, tc.wantProbe, queries)
			}
			if !tc.wantRestamp {
				if len(updates) != 0 || committed {
					t.Fatalf("database identity rewritten where it must be left alone:\n%s", strings.Join(updates, "\n"))
				}
				return
			}
			if len(updates) != 1 {
				t.Fatalf("want exactly one _project_id UPDATE, got %d\nqueries:\n%s", len(updates), queries)
			}
			wantCAS := "UPDATE metadata SET value = 'k8spilot' WHERE `key` = '_project_id' AND value = '" + minted + "'"
			if !strings.Contains(updates[0], wantCAS) {
				t.Fatalf("UPDATE is not a compare-and-swap on the minted id:\n got: %s\nwant: %s", updates[0], wantCAS)
			}
			if !committed {
				t.Fatalf("restamped metadata row was not Dolt-committed; a dirty metadata table blocks later bd migrations (gastownhall/beads#4566)\nqueries:\n%s", queries)
			}
		})
	}
}

// tabularCount is a fake-dolt shell command printing count as dolt's default
// tabular `sql -q` output prints a one-cell COUNT(*) result.
func tabularCount(count string) string {
	return fmt.Sprintf("printf '+-----+\\n| cnt |\\n+-----+\\n| %s   |\\n+-----+\\n'", count)
}
