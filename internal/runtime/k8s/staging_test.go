package k8s

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
	corev1 "k8s.io/api/core/v1"
)

func TestTarDirStripsOwnership(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sub", "file.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := tarDir(dir, &buf); err != nil {
		t.Fatal(err)
	}

	tr := tar.NewReader(&buf)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if hdr.Uid != 0 || hdr.Gid != 0 {
			t.Errorf("entry %q: want UID/GID 0/0, got %d/%d", hdr.Name, hdr.Uid, hdr.Gid)
		}
		if hdr.Uname != "" || hdr.Gname != "" {
			t.Errorf("entry %q: want empty Uname/Gname, got %q/%q", hdr.Name, hdr.Uname, hdr.Gname)
		}
	}
}

func TestRelativeCityWorkDir(t *testing.T) {
	city := filepath.Join(t.TempDir(), "city")
	tests := []struct {
		name    string
		workDir string
		want    string
		ok      bool
	}{
		{name: "nested", workDir: filepath.Join(city, "rigs", "team"), want: filepath.Join("rigs", "team"), ok: true},
		{name: "cleaned nested", workDir: city + string(filepath.Separator) + "rigs" + string(filepath.Separator) + ".." + string(filepath.Separator) + "rigs" + string(filepath.Separator) + "team" + string(filepath.Separator), want: filepath.Join("rigs", "team"), ok: true},
		{name: "city root", workDir: city + string(filepath.Separator)},
		{name: "outside", workDir: filepath.Join(filepath.Dir(city), "outside", "work")},
		{name: "shared-prefix sibling", workDir: filepath.Join(city+"-backup", "rigs", "team")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := relativeCityWorkDir(city, tc.workDir)
			if got != tc.want || ok != tc.ok {
				t.Fatalf("relativeCityWorkDir(%q, %q) = (%q, %v), want (%q, %v)", city, tc.workDir, got, ok, tc.want, tc.ok)
			}
		})
	}
}

func TestTarDirSkippingExactSubtree(t *testing.T) {
	city := t.TempDir()
	for name, content := range map[string]string{
		"rigs/team/active.txt":      "active workdir",
		"rigs/team/nested/file.txt": "nested workdir content",
		"rigs/teamwork/keep.txt":    "shared-prefix sibling",
		"rigs/other/keep.txt":       "ordinary city content",
	} {
		file := filepath.Join(city, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	var archive bytes.Buffer
	if _, err := tarDirWithSkip(city, skipExactSubtree(nil, filepath.Join("rigs", "team")), &archive, nil); err != nil {
		t.Fatalf("tarDirWithSkip: %v", err)
	}
	var entries []string
	tr := tar.NewReader(&archive)
	for {
		header, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		entries = append(entries, header.Name)
	}
	for _, skipped := range []string{"rigs/team", "rigs/team/active.txt", "rigs/team/nested", "rigs/team/nested/file.txt"} {
		if slices.Contains(entries, skipped) {
			t.Errorf("archive contains skipped subtree entry %q: %v", skipped, entries)
		}
	}
	for _, retained := range []string{"rigs/teamwork/keep.txt", "rigs/other/keep.txt"} {
		if !slices.Contains(entries, retained) {
			t.Errorf("archive omitted ordinary city entry %q: %v", retained, entries)
		}
	}
}

func TestTarFileStripsOwnership(t *testing.T) {
	f := filepath.Join(t.TempDir(), "test.txt")
	if err := os.WriteFile(f, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	info, err := os.Stat(f)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := tarFile(f, info, "test.txt", &buf); err != nil {
		t.Fatal(err)
	}

	tr := tar.NewReader(&buf)
	hdr, err := tr.Next()
	if err != nil {
		t.Fatal(err)
	}
	if hdr.Uid != 0 || hdr.Gid != 0 {
		t.Errorf("want UID/GID 0/0, got %d/%d", hdr.Uid, hdr.Gid)
	}
	if hdr.Uname != "" || hdr.Gname != "" {
		t.Errorf("want empty Uname/Gname, got %q/%q", hdr.Uname, hdr.Gname)
	}
}

func TestStageFilesStagesKiroPackOverlayAtWorkspaceRoot(t *testing.T) {
	workDir := t.TempDir()
	projectInstructions := filepath.Join(workDir, "AGENTS.md")
	if err := os.WriteFile(projectInstructions, []byte("project instructions"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", projectInstructions, err)
	}

	packOverlay := t.TempDir()
	agentConfig := filepath.Join(packOverlay, "per-provider", "kiro", ".kiro", "agents", "gascity.json")
	if err := os.MkdirAll(filepath.Dir(agentConfig), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", filepath.Dir(agentConfig), err)
	}
	if err := os.WriteFile(agentConfig, []byte(`{"name":"gascity"}`), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", agentConfig, err)
	}
	fallbackInstructions := filepath.Join(packOverlay, "per-provider", "kiro", "AGENTS.md")
	if err := os.WriteFile(fallbackInstructions, []byte("fallback instructions"), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", fallbackInstructions, err)
	}

	ops := newCapturingStageOps()
	_, err := stageFiles(context.Background(), ops, "gc-kiro", runtime.Config{
		WorkDir:         workDir,
		ProviderName:    "kiro",
		PackOverlayDirs: []string{packOverlay},
	}, "", io.Discard)
	if err != nil {
		t.Fatalf("stageFiles: %v", err)
	}

	if got := ops.files["/workspace/.kiro/agents/gascity.json"]; got != `{"name":"gascity"}` {
		t.Fatalf("staged Kiro agent config = %q, want root gascity config", got)
	}
	if _, ok := ops.files["/workspace/per-provider/kiro/.kiro/agents/gascity.json"]; ok {
		t.Fatal("Kiro provider overlay should be flattened, not staged under per-provider/kiro")
	}
	if got := ops.files["/workspace/AGENTS.md"]; got != "project instructions" {
		t.Fatalf("staged AGENTS.md = %q, want project instructions preserved", got)
	}
}

func TestStageFilesStagesKiroPackOverlayAtPodWorkDirForRigWorkDir(t *testing.T) {
	cityRoot := t.TempDir()
	workDir := filepath.Join(cityRoot, "rigs", "team")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", workDir, err)
	}
	rigInstructions := filepath.Join(workDir, "AGENTS.md")
	if err := os.WriteFile(rigInstructions, []byte("rig instructions"), 0o600); err != nil {
		t.Fatalf("WriteFile(%q): %v", rigInstructions, err)
	}
	rigFile := filepath.Join(workDir, "task.txt")
	if err := os.WriteFile(rigFile, []byte("rig payload"), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", rigFile, err)
	}

	packOverlay := t.TempDir()
	agentConfig := filepath.Join(packOverlay, "per-provider", "kiro", ".kiro", "agents", "gascity.json")
	if err := os.MkdirAll(filepath.Dir(agentConfig), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", filepath.Dir(agentConfig), err)
	}
	if err := os.WriteFile(agentConfig, []byte(`{"name":"gascity"}`), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", agentConfig, err)
	}
	fallbackInstructions := filepath.Join(packOverlay, "per-provider", "kiro", "AGENTS.md")
	if err := os.WriteFile(fallbackInstructions, []byte("fallback instructions"), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", fallbackInstructions, err)
	}

	ops := newCapturingStageOps()
	_, err := stageFiles(context.Background(), ops, "gc-kiro", runtime.Config{
		WorkDir:         workDir,
		ProviderName:    "kiro",
		PackOverlayDirs: []string{packOverlay},
	}, cityRoot, io.Discard)
	if err != nil {
		t.Fatalf("stageFiles: %v", err)
	}

	if got := ops.files["/workspace/rigs/team/.kiro/agents/gascity.json"]; got != `{"name":"gascity"}` {
		t.Fatalf("staged Kiro agent config = %q, want rig workdir gascity config", got)
	}
	if _, ok := ops.files["/workspace/.kiro/agents/gascity.json"]; ok {
		t.Fatal("rig-mode Kiro agent config should be staged under pod workdir, not workspace root")
	}
	if _, ok := ops.files["/workspace/per-provider/kiro/.kiro/agents/gascity.json"]; ok {
		t.Fatal("Kiro provider overlay should be flattened, not staged under per-provider/kiro")
	}
	if got := ops.files["/workspace/rigs/team/AGENTS.md"]; got != "rig instructions" {
		t.Fatalf("staged rig AGENTS.md = %q, want rig instructions preserved", got)
	}
	if got := ops.files["/workspace/rigs/team/task.txt"]; got != "rig payload" {
		t.Fatalf("staged rig workdir payload = %q, want copied under rig-relative workspace path", got)
	}
}

func TestStageFilesUsesNormalizedPodWorkDirForRigWorkDir(t *testing.T) {
	cityRoot := t.TempDir()
	workDir := filepath.Join(cityRoot, "rigs", "team")
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", workDir, err)
	}
	if err := os.WriteFile(filepath.Join(workDir, "task.txt"), []byte("rig payload"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	cfg := runtime.Config{
		WorkDir: cityRoot + "/rigs/./team",
		Env:     map[string]string{"GC_CITY": cityRoot + "/"},
	}
	ops := newCapturingStageOps()
	if _, err := stageFiles(context.Background(), ops, "gc-rig", cfg, cityRoot+"/", io.Discard); err != nil {
		t.Fatalf("stageFiles: %v", err)
	}
	if got := ops.files["/workspace/rigs/team/task.txt"]; got != "rig payload" {
		t.Fatalf("staged rig file = %q, want payload at normalized pod workdir", got)
	}
	if _, ok := ops.files["/workspace/task.txt"]; ok {
		t.Fatal("rig workdir payload was staged at workspace root instead of normalized rig path")
	}
}

func TestStageFilesUsesConcreteProviderOverlayName(t *testing.T) {
	workDir := t.TempDir()
	packOverlay := t.TempDir()

	kiroConfig := filepath.Join(packOverlay, "per-provider", "kiro", ".kiro", "agents", "gascity.json")
	if err := os.MkdirAll(filepath.Dir(kiroConfig), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", filepath.Dir(kiroConfig), err)
	}
	if err := os.WriteFile(kiroConfig, []byte(`{"name":"gascity"}`), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", kiroConfig, err)
	}
	claudeInstructions := filepath.Join(packOverlay, "per-provider", "claude", "CLAUDE.md")
	if err := os.MkdirAll(filepath.Dir(claudeInstructions), 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", filepath.Dir(claudeInstructions), err)
	}
	if err := os.WriteFile(claudeInstructions, []byte("claude instructions"), 0o644); err != nil {
		t.Fatalf("WriteFile(%q): %v", claudeInstructions, err)
	}

	ops := newCapturingStageOps()
	_, err := stageFiles(context.Background(), ops, "gc-kiro", runtime.Config{
		WorkDir:             workDir,
		ProviderName:        "claude",
		ProviderOverlayName: "kiro",
		PackOverlayDirs:     []string{packOverlay},
	}, "", io.Discard)
	if err != nil {
		t.Fatalf("stageFiles: %v", err)
	}

	if got := ops.files["/workspace/.kiro/agents/gascity.json"]; got != `{"name":"gascity"}` {
		t.Fatalf("staged Kiro agent config = %q, want root gascity config", got)
	}
	if _, ok := ops.files["/workspace/CLAUDE.md"]; ok {
		t.Fatal("staged Claude overlay for Kiro provider inheriting Claude launch behavior")
	}
}

func TestStageFilesSurfacesKiroPreservationWarning(t *testing.T) {
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte("project instructions"), 0o600); err != nil {
		t.Fatalf("write project instructions: %v", err)
	}

	packOverlay := t.TempDir()
	fallbackInstructions := filepath.Join(packOverlay, "per-provider", "kiro", "AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(fallbackInstructions), 0o755); err != nil {
		t.Fatalf("mkdir Kiro fallback instructions: %v", err)
	}
	if err := os.WriteFile(fallbackInstructions, []byte("fallback instructions"), 0o644); err != nil {
		t.Fatalf("write Kiro fallback instructions: %v", err)
	}

	var warnings bytes.Buffer
	ops := newCapturingStageOps()
	_, err := stageFiles(context.Background(), ops, "gc-kiro", runtime.Config{
		WorkDir:         workDir,
		ProviderName:    "kiro",
		PackOverlayDirs: []string{packOverlay},
	}, "", &warnings)
	if err != nil {
		t.Fatalf("stageFiles: %v", err)
	}
	if got := ops.files["/workspace/AGENTS.md"]; got != "project instructions" {
		t.Fatalf("staged AGENTS.md = %q, want project instructions preserved", got)
	}
	if got := warnings.String(); !strings.Contains(got, "overlay: preserving existing") || !strings.Contains(got, "AGENTS.md") {
		t.Fatalf("warnings = %q, want Kiro preservation warning", got)
	}
}

// A work dir that already holds gc's own Kiro fallback is seeded into the pod
// stage and then re-staged by the same overlay. Keeping it preserves nothing,
// so pod staging must stage the fallback without a warning.
func TestStageFilesQuietWhenWorkDirHoldsKiroFallback(t *testing.T) {
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte("fallback instructions"), 0o644); err != nil {
		t.Fatalf("write staged Kiro fallback: %v", err)
	}

	packOverlay := t.TempDir()
	fallbackInstructions := filepath.Join(packOverlay, "per-provider", "kiro", "AGENTS.md")
	if err := os.MkdirAll(filepath.Dir(fallbackInstructions), 0o755); err != nil {
		t.Fatalf("mkdir Kiro fallback instructions: %v", err)
	}
	if err := os.WriteFile(fallbackInstructions, []byte("fallback instructions"), 0o644); err != nil {
		t.Fatalf("write Kiro fallback instructions: %v", err)
	}

	var warnings bytes.Buffer
	ops := newCapturingStageOps()
	_, err := stageFiles(context.Background(), ops, "gc-kiro", runtime.Config{
		WorkDir:         workDir,
		ProviderName:    "kiro",
		PackOverlayDirs: []string{packOverlay},
	}, "", &warnings)
	if err != nil {
		t.Fatalf("stageFiles: %v", err)
	}
	if got := ops.files["/workspace/AGENTS.md"]; got != "fallback instructions" {
		t.Fatalf("staged AGENTS.md = %q, want the Kiro fallback", got)
	}
	if got := warnings.String(); got != "" {
		t.Fatalf("warnings = %q, want none for a work dir that already holds the fallback", got)
	}
}

func TestStageFilesPropagatesFatalProviderOverlayError(t *testing.T) {
	workDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(workDir, "AGENTS.md"), []byte("project instructions"), 0o600); err != nil {
		t.Fatalf("write project instructions: %v", err)
	}

	packOverlay := t.TempDir()
	nestedInstructions := filepath.Join(packOverlay, "per-provider", "kiro", "AGENTS.md", "nested.md")
	if err := os.MkdirAll(filepath.Dir(nestedInstructions), 0o755); err != nil {
		t.Fatalf("mkdir Kiro nested instructions: %v", err)
	}
	if err := os.WriteFile(nestedInstructions, []byte("nested instructions"), 0o644); err != nil {
		t.Fatalf("write Kiro nested instructions: %v", err)
	}

	var warnings bytes.Buffer
	ops := newCapturingStageOps()
	_, err := stageFiles(context.Background(), ops, "gc-kiro", runtime.Config{
		WorkDir:         workDir,
		ProviderName:    "kiro",
		PackOverlayDirs: []string{packOverlay},
	}, "", &warnings)
	if err == nil {
		t.Fatal("stageFiles succeeded, want fatal provider overlay error")
	}
	if got := err.Error(); !strings.Contains(got, "staging pack overlay") || !strings.Contains(got, "AGENTS.md") {
		t.Fatalf("stageFiles error = %q, want pack overlay AGENTS.md context", got)
	}
	if strings.Contains(warnings.String(), "staging pack overlay") {
		t.Fatalf("fatal provider overlay error was demoted to warning: %q", warnings.String())
	}
}

func TestStageFilesFailsClosedWhenStreamedCopyFails(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cfg     func(src string) runtime.Config
		wantErr string
	}{
		{
			name:    "workdir",
			cfg:     func(src string) runtime.Config { return runtime.Config{WorkDir: src} },
			wantErr: "staging workdir",
		},
		{
			name: "copy_files directory",
			cfg: func(src string) runtime.Config {
				return runtime.Config{CopyFiles: []runtime.CopyEntry{{Src: src, RelDst: "data"}}}
			},
			wantErr: "staging copy_file",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := t.TempDir()
			if err := os.WriteFile(filepath.Join(src, "a.txt"), []byte("first entry"), 0o644); err != nil {
				t.Fatal(err)
			}
			removedDir := filepath.Join(src, "z-dir")
			if err := os.Mkdir(removedDir, 0o755); err != nil {
				t.Fatal(err)
			}
			ops := &streamStageOps{onTarStdin: func(_ context.Context, stdin io.Reader) error {
				// a.txt's header has reached the pod and its producer is blocked
				// on the body, so the walk has not yet reached z-dir.
				if _, err := tar.NewReader(stdin).Next(); err != nil {
					return err
				}
				if err := os.Remove(removedDir); err != nil {
					return err
				}
				_, err := io.Copy(io.Discard, stdin)
				return err
			}}

			var warnings bytes.Buffer
			_, err := stageFiles(context.Background(), ops, "gc-stream", tc.cfg(src), "", &warnings)
			if !errors.Is(err, os.ErrNotExist) || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("stageFiles error = %v, want %q wrapping the walk failure", err, tc.wantErr)
			}
			if ops.ran("touch", "/workspace/.gc-ready") {
				t.Fatal("stageFiles released the init container onto a partially extracted tree")
			}
			if warnings.Len() != 0 {
				t.Fatalf("warnings = %q, want the copy failure returned instead", warnings.String())
			}
		})
	}
}

func TestStageFilesSkipsAbsentSources(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "missing")
	ops := &streamStageOps{onTarStdin: func(context.Context, io.Reader) error {
		return errors.New("an absent source was streamed")
	}}

	var warnings bytes.Buffer
	workDirStaged, err := stageFiles(context.Background(), ops, "gc-absent", runtime.Config{
		WorkDir:   missing,
		CopyFiles: []runtime.CopyEntry{{Src: missing, RelDst: "data"}},
	}, "", &warnings)
	if err != nil {
		t.Fatalf("stageFiles: %v", err)
	}
	if workDirStaged {
		t.Fatal("stageFiles reported an absent workdir as staged")
	}
	if !ops.ran("touch", "/workspace/.gc-ready") {
		t.Fatal("stageFiles did not release the init container")
	}
	if warnings.Len() != 0 {
		t.Fatalf("warnings = %q, want absent sources skipped silently", warnings.String())
	}
}

func TestStageFilesReportsWorkDirStagedOnlyAfterSuccessfulCopy(t *testing.T) {
	t.Run("streamed directory copy succeeds", func(t *testing.T) {
		city := t.TempDir()
		workDir := filepath.Join(city, "rigs", "team")
		if err := os.MkdirAll(workDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(workDir, "task.txt"), []byte("task"), 0o644); err != nil {
			t.Fatal(err)
		}
		staged, err := stageFiles(context.Background(), newCapturingStageOps(), "pod", runtime.Config{WorkDir: workDir}, city, io.Discard)
		if err != nil {
			t.Fatalf("stageFiles: %v", err)
		}
		if !staged {
			t.Fatal("stageFiles reported a completed workdir copy as unstaged")
		}
	})

	for _, tc := range []struct {
		name    string
		workDir func(t *testing.T) string
	}{
		{name: "unavailable source", workDir: func(t *testing.T) string { return filepath.Join(t.TempDir(), "missing") }},
		{name: "non-directory source", workDir: func(t *testing.T) string {
			file := filepath.Join(t.TempDir(), "workdir")
			if err := os.WriteFile(file, []byte("not a directory"), 0o644); err != nil {
				t.Fatal(err)
			}
			return file
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			staged, err := stageFiles(context.Background(), newCapturingStageOps(), "pod", runtime.Config{WorkDir: tc.workDir(t)}, "", io.Discard)
			if err != nil {
				t.Fatalf("stageFiles: %v", err)
			}
			if staged {
				t.Fatal("stageFiles authorized an unavailable or non-directory workdir")
			}
		})
	}

	t.Run("streamed copy fails", func(t *testing.T) {
		workDir := t.TempDir()
		copyErr := errors.New("stream rejected")
		ops := &streamStageOps{onTarStdin: func(context.Context, io.Reader) error { return copyErr }}
		staged, err := stageFiles(context.Background(), ops, "pod", runtime.Config{WorkDir: workDir}, "", io.Discard)
		if staged || !errors.Is(err, copyErr) {
			t.Fatalf("stageFiles = (%v, %v), want (false, %v)", staged, err, copyErr)
		}
	})
}

func TestInitCityInPodSkipsSuccessfullyStagedNestedWorkDir(t *testing.T) {
	city := t.TempDir()
	workDir := filepath.Join(city, "rigs", "team")
	for name, content := range map[string]string{
		"active.txt":      "active workdir",
		"nested/task.txt": "nested active workdir content",
	} {
		file := filepath.Join(workDir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, content := range map[string]string{
		"rigs/teamwork/keep.txt": "shared-prefix sibling",
		"rigs/other/keep.txt":    "ordinary city content",
	} {
		file := filepath.Join(city, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	stageOps := newCapturingStageOps()
	workDirStaged, err := stageFiles(context.Background(), stageOps, "pod", runtime.Config{WorkDir: workDir}, city, io.Discard)
	if err != nil {
		t.Fatalf("stageFiles: %v", err)
	}
	if !workDirStaged {
		t.Fatal("nested workdir copy did not complete")
	}
	if stageOps.files["/workspace/rigs/team/active.txt"] != "active workdir" {
		t.Fatal("dedicated workdir copy did not reach its projected workspace path")
	}
	skipRel := cityTemplateSkipRel(workDirStaged, city, workDir)
	if skipRel != filepath.Join("rigs", "team") {
		t.Fatalf("city template exclusion = %q, want %q", skipRel, filepath.Join("rigs", "team"))
	}

	cityOps := newCapturingStageOps()
	if err := initCityInPod(context.Background(), cityOps, "pod", city, skipRel, nil, io.Discard); err != nil {
		t.Fatalf("initCityInPod: %v", err)
	}
	for _, skipped := range []string{"/tmp/city-src/rigs/team/active.txt", "/tmp/city-src/rigs/team/nested/task.txt"} {
		if _, ok := cityOps.files[skipped]; ok {
			t.Errorf("city template recopied successfully staged workdir file %q", skipped)
		}
	}
	for path, want := range map[string]string{
		"/tmp/city-src/rigs/teamwork/keep.txt": "shared-prefix sibling",
		"/tmp/city-src/rigs/other/keep.txt":    "ordinary city content",
	} {
		if got := cityOps.files[path]; got != want {
			t.Errorf("city template file %q = %q, want %q", path, got, want)
		}
	}
}

// writeTestTree writes each slash-separated relative path under root with its
// content.
func writeTestTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for name, content := range files {
		file := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// assertPodEntries checks that no streamed entry equals or lies under an
// excluded path, and that every kept path was streamed with its content.
func assertPodEntries(t *testing.T, ops *capturingStageOps, excluded []string, kept map[string]string) {
	t.Helper()
	for _, entry := range ops.entries {
		for _, ex := range excluded {
			if entry == ex || strings.HasPrefix(entry, ex+"/") {
				t.Errorf("pod copy streamed excluded entry %q (rule %q)", entry, ex)
			}
		}
	}
	for path, want := range kept {
		if got, ok := ops.files[path]; !ok || got != want {
			t.Errorf("pod copy file %q = %q (present %v), want %q", path, got, ok, want)
		}
	}
}

// Every cityTemplateBackupGlobs entry is a well-formed filepath.Match pattern,
// so isCityTemplateBackup never meets a pattern error.
func TestCityTemplateBackupGlobsAreValid(t *testing.T) {
	for _, glob := range cityTemplateBackupGlobs {
		if _, err := filepath.Match(glob, "probe"); err != nil {
			t.Errorf("cityTemplateBackupGlobs entry %q: %v", glob, err)
		}
	}
}

// The city template copy leaves out stray backups (cityTemplateBackupGlobs),
// files or directories, at the city root and at any depth, and keeps names
// that only look like them.
func TestInitCityInPodLeavesOutStrayBackups(t *testing.T) {
	city := t.TempDir()
	writeTestTree(t, city, map[string]string{
		// Excluded: backups at the root.
		".respaldo-city.toml-20261209":   "respaldo",
		"city.toml.bak":                  "bak",
		"pack.toml.bak.1":                "bak dot",
		"city.toml.bak-20261209T1200Z":   "bak dash",
		".local.pyyaml-6.0":              "local leftover",
		".respaldo-agents/worker/a.toml": "respaldo dir",
		"formulas.bak/f.toml":            "bak dir",
		// Excluded: backups nested in the city and in a rig.
		"agents/worker/.respaldo-agent.toml": "nested respaldo",
		"agents/worker/agent.toml.bak":       "nested bak",
		"formulas/f.toml.bak.2":              "nested bak dot",
		"rigs/team/src/main.go.bak-old":      "rig bak dash",
		"rigs/team/.local.cache/blob":        "rig local dir",
		".gc/cache/packs/p/pack.toml.bak":    "kept runtime path bak",
		// Kept: names that only look like backups.
		"city.toml":                   "[workspace]\n",
		"bakery.toml":                 "bakery",
		"formulas/review.baking.toml": "baking",
		"assets/bak.txt":              "bak stem",
		"assets/notes.backup":         "backup suffix",
		"assets/respaldo-notes.md":    "no leading dot",
		"city.local.toml":             "local infix",
		".localrc":                    "local prefix without dot",
		"rigs/team/.local/share/x":    "dot-local dir",
		".gc/cache/packs/p/pack.toml": "cached pack",
	})

	ops := newCapturingStageOps()
	if err := initCityInPod(context.Background(), ops, "pod", city, "", nil, io.Discard); err != nil {
		t.Fatalf("initCityInPod: %v", err)
	}

	const dst = "/tmp/city-src/"
	excluded := []string{
		dst + ".respaldo-city.toml-20261209",
		dst + "city.toml.bak",
		dst + "pack.toml.bak.1",
		dst + "city.toml.bak-20261209T1200Z",
		dst + ".local.pyyaml-6.0",
		dst + ".respaldo-agents",
		dst + "formulas.bak",
		dst + "agents/worker/.respaldo-agent.toml",
		dst + "agents/worker/agent.toml.bak",
		dst + "formulas/f.toml.bak.2",
		dst + "rigs/team/src/main.go.bak-old",
		dst + "rigs/team/.local.cache",
		dst + ".gc/cache/packs/p/pack.toml.bak",
	}
	kept := map[string]string{
		dst + "city.toml":                   "[workspace]\n",
		dst + "bakery.toml":                 "bakery",
		dst + "formulas/review.baking.toml": "baking",
		dst + "assets/bak.txt":              "bak stem",
		dst + "assets/notes.backup":         "backup suffix",
		dst + "assets/respaldo-notes.md":    "no leading dot",
		dst + "city.local.toml":             "local infix",
		dst + ".localrc":                    "local prefix without dot",
		dst + "rigs/team/.local/share/x":    "dot-local dir",
		dst + ".gc/cache/packs/p/pack.toml": "cached pack",
	}
	assertPodEntries(t, ops, excluded, kept)
}

// The city template copy never carries Dolt server state (data dirs, logs,
// the grant store), bd backups, or the controller's .gc runtime state, and
// still carries the config gc init --from and the pod's stores need.
func TestInitCityInPodLeavesOutDoltAndRuntimeState(t *testing.T) {
	city := t.TempDir()
	writeTestTree(t, city, map[string]string{
		// Excluded: city store Dolt server state.
		".beads/dolt/.doltcfg/privileges.db":    "grant store",
		".beads/dolt/hq/.dolt/noms/abc123":      "noms chunk",
		".beads/dolt/hq/.dolt/noms/manifest":    "noms manifest",
		".beads/dolt/proxy.log":                 "proxy log",
		".beads/dolt/server.log":                "server log",
		".beads/dolt/config.yaml":               "server config",
		"rigs/team/.beads/dolt/.doltcfg/x.db":   "rig grant store",
		"rigs/team/.beads/dolt/rt/.dolt/noms/a": "rig noms",
		// Excluded: bd backups and Dolt global config.
		".dolt-backup/hq/manifest": "backup",
		".dolt/config_global.json": "dolt global config",
		// Excluded: controller runtime state under .gc.
		".gc/runtime/session-reconciler/trace-0001.jsonl": "trace",
		".gc/events.jsonl":                "events",
		".gc/events.jsonl.archive-1-2.gz": "archived events",
		".gc/usage.jsonl":                 "usage",
		".gc/services/api/service.log":    "service log",
		".gc/agents/mayor/state.json":     "agent state",
		".gc/session-name-locks/x.lock":   "lock",
		".gc/settings.json":               "settings",
		".gc/zz-later-state/file":         "state sorting after kept entries",
		// Kept: city config.
		"city.toml":                "[workspace]\n",
		"pack.toml":                "[pack]\n",
		"agents/worker/agent.toml": "agent",
		"formulas/f.toml":          "formula",
		// Kept: store config, including names that only look like Dolt state.
		".beads/metadata.json":           "metadata",
		".beads/config.yaml":             "bd config",
		".beads/identity.toml":           "identity",
		".beads/dolt-backup.json":        "backup registration",
		".beads/dolt.gate.lock":          "",
		"rigs/team/.beads/metadata.json": "rig metadata",
		"rigs/team/src/main.go":          "package main",
		"rigs/team/doltish/dolt/file":    "not under .beads",
		// Kept: .gc config that loading the template's city.toml can read.
		".gc/cache/packs/p/pack.toml":    "cached pack",
		".gc/cache/includes/i/city.toml": "cached include",
		".gc/system/packs/s/pack.toml":   "system pack",
		".gc/site.toml":                  "site binding",
	})

	ops := newCapturingStageOps()
	var log bytes.Buffer
	if err := initCityInPod(context.Background(), ops, "pod", city, "", nil, &log); err != nil {
		t.Fatalf("initCityInPod: %v", err)
	}

	const dst = "/tmp/city-src/"
	excluded := []string{
		dst + ".beads/dolt",
		dst + "rigs/team/.beads/dolt",
		dst + ".dolt-backup",
		dst + ".dolt",
		dst + ".gc/runtime",
		dst + ".gc/events.jsonl",
		dst + ".gc/events.jsonl.archive-1-2.gz",
		dst + ".gc/usage.jsonl",
		dst + ".gc/services",
		dst + ".gc/agents",
		dst + ".gc/session-name-locks",
		dst + ".gc/settings.json",
		dst + ".gc/zz-later-state",
	}
	kept := map[string]string{
		dst + "city.toml":                      "[workspace]\n",
		dst + "pack.toml":                      "[pack]\n",
		dst + "agents/worker/agent.toml":       "agent",
		dst + "formulas/f.toml":                "formula",
		dst + ".beads/metadata.json":           "metadata",
		dst + ".beads/config.yaml":             "bd config",
		dst + ".beads/identity.toml":           "identity",
		dst + ".beads/dolt-backup.json":        "backup registration",
		dst + ".beads/dolt.gate.lock":          "",
		dst + "rigs/team/.beads/metadata.json": "rig metadata",
		dst + "rigs/team/src/main.go":          "package main",
		dst + "rigs/team/doltish/dolt/file":    "not under .beads",
		dst + ".gc/cache/packs/p/pack.toml":    "cached pack",
		dst + ".gc/cache/includes/i/city.toml": "cached include",
		dst + ".gc/system/packs/s/pack.toml":   "system pack",
		dst + ".gc/site.toml":                  "site binding",
	}
	assertPodEntries(t, ops, excluded, kept)

	// One payload line per start, naming entries and bytes.
	line := strings.TrimSpace(log.String())
	if strings.Count(line, "\n") != 0 || !strings.Contains(line, "copied city template "+city+" to pod pod:/tmp/city-src") {
		t.Fatalf("payload log = %q, want one copied-city-template line", log.String())
	}
	wantEntries := fmt.Sprintf(": %d entries, ", len(ops.entries))
	if !strings.Contains(line, wantEntries) || !strings.Contains(line, " bytes in ") {
		t.Fatalf("payload log = %q, want %q and a byte count", line, wantEntries)
	}
}

// A workdir streamed by stageFiles never carries a rig store's Dolt server
// state, and keeps the store files initBeadsInPod reads.
func TestStageFilesWorkDirCopyLeavesOutDoltState(t *testing.T) {
	workDir := t.TempDir()
	writeTestTree(t, workDir, map[string]string{
		".beads/dolt/.doltcfg/privileges.db": "grant store",
		".beads/dolt/rt/.dolt/noms/abc":      "noms",
		".beads/dolt/sql-server.log":         "server log",
		".beads/metadata.json":               "metadata",
		".beads/config.yaml":                 "bd config",
		".beads/identity.toml":               "identity",
		"src/main.go":                        "package main",
	})

	ops := newCapturingStageOps()
	staged, err := stageFiles(context.Background(), ops, "pod", runtime.Config{WorkDir: workDir}, "", io.Discard)
	if err != nil {
		t.Fatalf("stageFiles: %v", err)
	}
	if !staged {
		t.Fatal("workdir copy did not complete")
	}
	podWorkDir := projectedPodWorkDirForCity(controllerCityPath(nil), workDir)
	assertPodEntries(t, ops,
		[]string{path.Join(podWorkDir, ".beads/dolt")},
		map[string]string{
			path.Join(podWorkDir, ".beads/metadata.json"): "metadata",
			path.Join(podWorkDir, ".beads/config.yaml"):   "bd config",
			path.Join(podWorkDir, ".beads/identity.toml"): "identity",
			path.Join(podWorkDir, "src/main.go"):          "package main",
		})
}

func TestPodCopySkipRules(t *testing.T) {
	tests := []struct {
		rel       string
		isDir     bool
		doltState bool
		cityTmpl  bool
	}{
		{rel: ".beads/dolt", isDir: true, doltState: true, cityTmpl: true},
		{rel: "rigs/a/.beads/dolt", isDir: true, doltState: true, cityTmpl: true},
		{rel: ".beads/dolt/.doltcfg/privileges.db", doltState: true, cityTmpl: true},
		{rel: ".beads", isDir: true},
		{rel: ".beads/dolt-backup.json"},
		{rel: ".beads/dolt.gate.lock"},
		{rel: ".beads/metadata.json"},
		{rel: "dolt", isDir: true},
		{rel: "src/.beadsdolt", isDir: true},
		{rel: ".dolt-backup", isDir: true, cityTmpl: true},
		{rel: ".dolt", isDir: true, cityTmpl: true},
		{rel: "rigs/a/.dolt", isDir: true},
		{rel: ".gc", isDir: true},
		{rel: ".gc/runtime", isDir: true, cityTmpl: true},
		{rel: ".gc/events.jsonl", cityTmpl: true},
		{rel: ".gc/cache", isDir: true},
		{rel: ".gc/cache/packs/p/pack.toml"},
		{rel: ".gc/cachex", isDir: true, cityTmpl: true},
		{rel: ".gc/system/packs", isDir: true},
		{rel: ".gc/site.toml"},
		{rel: ".gc/site.toml.bak", cityTmpl: true},
		{rel: "rigs/a/.gc/runtime", isDir: true},
	}
	for _, tc := range tests {
		rel := filepath.FromSlash(tc.rel)
		if got := skipPodDoltState(rel, tc.isDir); got != tc.doltState {
			t.Errorf("skipPodDoltState(%q) = %v, want %v", tc.rel, got, tc.doltState)
		}
		if got := skipCityTemplateState(rel, tc.isDir); got != tc.cityTmpl {
			t.Errorf("skipCityTemplateState(%q) = %v, want %v", tc.rel, got, tc.cityTmpl)
		}
	}
}

func TestInitCityInPodKeepsUnstagedWorkDirInTemplate(t *testing.T) {
	city := t.TempDir()
	workDir := filepath.Join(city, "rigs", "team")
	if err := os.MkdirAll(filepath.Dir(workDir), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(workDir, []byte("unstaged workdir"), 0o644); err != nil {
		t.Fatal(err)
	}

	workDirStaged, err := stageFiles(context.Background(), newCapturingStageOps(), "pod", runtime.Config{WorkDir: workDir}, city, io.Discard)
	if err != nil {
		t.Fatalf("stageFiles: %v", err)
	}
	if workDirStaged {
		t.Fatal("non-directory workdir was reported as staged")
	}
	skipRel := cityTemplateSkipRel(workDirStaged, city, workDir)
	if skipRel != "" {
		t.Fatalf("unstaged workdir exclusion = %q, want empty", skipRel)
	}

	cityOps := newCapturingStageOps()
	if err := initCityInPod(context.Background(), cityOps, "pod", city, skipRel, nil, io.Discard); err != nil {
		t.Fatalf("initCityInPod: %v", err)
	}
	if got := cityOps.files["/tmp/city-src/rigs/team"]; got != "unstaged workdir" {
		t.Fatalf("city template workdir = %q, want the unstaged source file", got)
	}
}

func TestWaitForExecReadySucceedsImmediately(t *testing.T) {
	ops := &execReadyOps{}

	if err := waitForExecReady(context.Background(), ops, "pod", time.Second); err != nil {
		t.Fatalf("waitForExecReady: %v", err)
	}
	if got := ops.calls; got != 1 {
		t.Fatalf("exec calls = %d, want 1", got)
	}
	if got := ops.commands[0]; len(got) != 1 || got[0] != "true" {
		t.Fatalf("probe command = %v, want [true]", got)
	}
}

func TestWaitForExecReadyRetriesTransientErrors(t *testing.T) {
	ops := &execReadyOps{
		errors: []error{
			errors.New("container not found"),
			errors.New("container not found"),
			nil,
		},
	}

	if err := waitForExecReady(context.Background(), ops, "pod", 2*time.Second); err != nil {
		t.Fatalf("waitForExecReady: %v", err)
	}
	if got := ops.calls; got != 3 {
		t.Fatalf("exec calls = %d, want 3", got)
	}
}

func TestWaitForExecReadyTimeoutPreservesLastError(t *testing.T) {
	ops := &execReadyOps{errors: []error{errors.New("spdy endpoint unavailable")}}

	err := waitForExecReady(context.Background(), ops, "pod", time.Millisecond)
	if err == nil {
		t.Fatal("waitForExecReady succeeded, want timeout error")
	}
	if !strings.Contains(err.Error(), "exec not ready in pod/stage after 1ms") {
		t.Fatalf("error = %q, want timeout context", err)
	}
	if !errors.Is(err, ops.errors[0]) {
		t.Fatalf("error = %v, want wrapped last exec error %v", err, ops.errors[0])
	}
}

func TestWaitForExecReadyReturnsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ops := &execReadyOps{errors: []error{errors.New("container not found")}}
	cancel()

	err := waitForExecReady(ctx, ops, "pod", time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("waitForExecReady error = %v, want context.Canceled", err)
	}
	if got := ops.calls; got != 0 {
		t.Fatalf("exec calls after context cancellation = %d, want 0", got)
	}
}

func TestWaitForExecReadyReturnsContextCancellationDuringDelay(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	firstProbe := make(chan struct{})
	ops := &execReadyOps{
		errors: []error{errors.New("container not found")},
		afterExec: func() {
			go func() {
				time.Sleep(10 * time.Millisecond)
				cancel()
			}()
		},
		firstProbeCh: firstProbe,
	}

	err := waitForExecReady(ctx, ops, "pod", time.Second)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("waitForExecReady error = %v, want context.Canceled", err)
	}
	select {
	case <-firstProbe:
	default:
		t.Fatal("exec probe was not attempted before cancellation")
	}
	if got := ops.calls; got != 1 {
		t.Fatalf("exec calls = %d, want 1", got)
	}
}

type capturingStageOps struct {
	files map[string]string
	// entries lists every streamed tar entry, directories included, as its
	// pod path.
	entries []string
}

func newCapturingStageOps() *capturingStageOps {
	return &capturingStageOps{files: make(map[string]string)}
}

func (o *capturingStageOps) createPod(context.Context, *corev1.Pod) (*corev1.Pod, error) {
	return nil, nil
}

func (o *capturingStageOps) getPod(context.Context, string) (*corev1.Pod, error) {
	return &corev1.Pod{
		Status: corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{{
				State: corev1.ContainerState{
					Running: &corev1.ContainerStateRunning{},
				},
			}},
		},
	}, nil
}

func (o *capturingStageOps) deletePod(context.Context, string, int64) error {
	return nil
}

func (o *capturingStageOps) listPods(context.Context, string, string) ([]corev1.Pod, error) {
	return nil, nil
}

func (o *capturingStageOps) execInPod(_ context.Context, _, _ string, cmd []string, stdin io.Reader) (string, error) {
	dstDir := ""
	switch {
	case len(cmd) == 6 && cmd[0] == "sh" && cmd[4] != "" && cmd[5] == archiveExtractAck:
		dstDir = cmd[4]
	case len(cmd) == 5 && cmd[0] == "tar" && cmd[3] == "-C":
		dstDir = cmd[4]
	}
	if dstDir != "" && stdin != nil {
		tr := tar.NewReader(stdin)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				return "", err
			}
			o.entries = append(o.entries, path.Join(dstDir, hdr.Name))
			if hdr.FileInfo().IsDir() {
				continue
			}
			data, err := io.ReadAll(tr)
			if err != nil {
				return "", err
			}
			o.files[path.Join(dstDir, hdr.Name)] = string(data)
		}
		return archiveExtractAck + "\n", nil
	}
	return "", nil
}

type execReadyOps struct {
	errors       []error
	calls        int
	commands     [][]string
	afterExec    func()
	firstProbeCh chan<- struct{}
}

func (o *execReadyOps) createPod(context.Context, *corev1.Pod) (*corev1.Pod, error) {
	return nil, nil
}

func (o *execReadyOps) getPod(context.Context, string) (*corev1.Pod, error) {
	return nil, nil
}

func (o *execReadyOps) deletePod(context.Context, string, int64) error {
	return nil
}

func (o *execReadyOps) listPods(context.Context, string, string) ([]corev1.Pod, error) {
	return nil, nil
}

func (o *execReadyOps) execInPod(_ context.Context, _, _ string, cmd []string, _ io.Reader) (string, error) {
	o.calls++
	o.commands = append(o.commands, append([]string(nil), cmd...))
	if o.firstProbeCh != nil && o.calls == 1 {
		close(o.firstProbeCh)
	}
	if o.afterExec != nil {
		o.afterExec()
	}
	if o.calls <= len(o.errors) {
		return "", o.errors[o.calls-1]
	}
	return "", nil
}

// streamStageOps is a k8sOps whose tar-extract exec is driven by a test hook,
// so tests control how (and whether) the streamed archive is consumed.
type streamStageOps struct {
	capturingStageOps
	onTarStdin func(ctx context.Context, stdin io.Reader) error
	omitAck    bool
	commands   [][]string
}

type stagingWriteFunc func([]byte) (int, error)

func (f stagingWriteFunc) Write(p []byte) (int, error) { return f(p) }

func (o *streamStageOps) ran(cmd ...string) bool {
	return slices.ContainsFunc(o.commands, func(got []string) bool { return slices.Equal(got, cmd) })
}

func (o *streamStageOps) execInPod(ctx context.Context, pod, container string, cmd []string, stdin io.Reader) (string, error) {
	o.commands = append(o.commands, slices.Clone(cmd))
	if len(cmd) == 6 && cmd[0] == "sh" && stdin != nil {
		if err := o.onTarStdin(ctx, stdin); err != nil {
			return "", err
		}
		if o.omitAck {
			return "", nil
		}
		return archiveExtractAck + "\n", nil
	}
	return o.capturingStageOps.execInPod(ctx, pod, container, cmd, stdin)
}

// writeLargeTree fills dir with files whose archive far exceeds any pipe or
// tar block size, so a producer cannot finish without the consumer reading.
func writeLargeTree(t *testing.T, dir string) {
	t.Helper()
	chunk := bytes.Repeat([]byte("0123456789abcdef"), 64*1024) // 1 MiB
	for i := range 4 {
		if err := os.WriteFile(filepath.Join(dir, "big"+string(rune('0'+i))), chunk, 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func runWithin(t *testing.T, name string, fn func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not return: producer or consumer left blocked", name)
	}
}

func TestCopyDirToPodStreamsArchiveToExec(t *testing.T) {
	src := t.TempDir()
	writeLargeTree(t, src)
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "small.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	got := map[string]int{}
	replacement := bytes.Repeat([]byte("changed!"), 128*1024) // 1 MiB
	ops := &streamStageOps{onTarStdin: func(_ context.Context, stdin io.Reader) error {
		// The producer must still be blocked on an earlier entry here. A
		// prebuilt archive would contain the old big3 bytes.
		if err := os.WriteFile(filepath.Join(src, "big3"), replacement, 0o644); err != nil {
			return err
		}
		tr := tar.NewReader(stdin)
		for {
			hdr, err := tr.Next()
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			body, err := io.ReadAll(tr)
			if err != nil {
				return err
			}
			got[hdr.Name] = len(body)
			if hdr.Name == "big3" && !bytes.Equal(body, replacement) {
				return errors.New("big3 was archived before exec began consuming stdin")
			}
		}
	}}

	if err := copyDirToPod(context.Background(), ops, "pod", "stage", src, "/dst"); err != nil {
		t.Fatalf("copyDirToPod: %v", err)
	}
	for name, want := range map[string]int{"big0": 1 << 20, "big3": 1 << 20, "sub/small.txt": 5} {
		if got[name] != want {
			t.Errorf("entry %q size = %d, want %d (entries: %v)", name, got[name], want, got)
		}
	}
}

func TestCopyDirToPodPreservesArchiveContents(t *testing.T) {
	src := t.TempDir()
	writeLargeTree(t, src)
	ops := newCapturingStageOps()

	if err := copyDirToPod(context.Background(), ops, "pod", "stage", src, "/dst"); err != nil {
		t.Fatalf("copyDirToPod: %v", err)
	}
	want, err := os.ReadFile(filepath.Join(src, "big2"))
	if err != nil {
		t.Fatal(err)
	}
	if ops.files["/dst/big2"] != string(want) {
		t.Fatalf("extracted /dst/big2 differs from source (len %d vs %d)", len(ops.files["/dst/big2"]), len(want))
	}
}

func TestCopyDirToPodExecFailureBeforeReadingReleasesProducer(t *testing.T) {
	src := t.TempDir()
	writeLargeTree(t, src)
	execErr := errors.New("tar: not found")
	ops := &streamStageOps{onTarStdin: func(context.Context, io.Reader) error { return execErr }}

	var err error
	runWithin(t, "copyDirToPod", func() {
		err = copyDirToPod(context.Background(), ops, "pod", "stage", src, "/dst")
	})
	if !errors.Is(err, execErr) {
		t.Fatalf("copyDirToPod error = %v, want %v", err, execErr)
	}
}

func TestCopyDirToPodExecFailureMidStreamReleasesProducer(t *testing.T) {
	src := t.TempDir()
	writeLargeTree(t, src)
	execErr := errors.New("stream reset by peer")
	ops := &streamStageOps{onTarStdin: func(_ context.Context, stdin io.Reader) error {
		if _, err := io.ReadFull(stdin, make([]byte, 64*1024)); err != nil {
			return err
		}
		return execErr
	}}

	var err error
	runWithin(t, "copyDirToPod", func() {
		err = copyDirToPod(context.Background(), ops, "pod", "stage", src, "/dst")
	})
	if !errors.Is(err, execErr) {
		t.Fatalf("copyDirToPod error = %v, want %v", err, execErr)
	}
}

func TestCopyDirToPodCancellationReleasesProducer(t *testing.T) {
	src := t.TempDir()
	writeLargeTree(t, src)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ops := &streamStageOps{onTarStdin: func(ctx context.Context, stdin io.Reader) error {
		if _, err := io.ReadFull(stdin, make([]byte, 64*1024)); err != nil {
			return err
		}
		cancel()
		<-ctx.Done() // the real exec stops streaming when its context ends
		return ctx.Err()
	}}

	var err error
	runWithin(t, "copyDirToPod", func() {
		err = copyDirToPod(ctx, ops, "pod", "stage", src, "/dst")
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("copyDirToPod error = %v, want context.Canceled", err)
	}
}

func TestTarDirWalkFailureDoesNotWriteTrailer(t *testing.T) {
	src := t.TempDir()
	payload := bytes.Repeat([]byte("x"), 512)
	if err := os.WriteFile(filepath.Join(src, "a.txt"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	removedDir := filepath.Join(src, "z-dir")
	if err := os.Mkdir(removedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var archive bytes.Buffer
	removed := false
	w := stagingWriteFunc(func(p []byte) (int, error) {
		n, err := archive.Write(p)
		if err == nil && !removed && bytes.Equal(p, payload) {
			removed = true
			if removeErr := os.Remove(removedDir); removeErr != nil {
				return n, removeErr
			}
		}
		return n, err
	})
	err := tarDir(src, w)
	if !os.IsNotExist(err) {
		t.Fatalf("tarDir error = %v, want missing next directory", err)
	}
	if !removed {
		t.Fatal("test did not remove the directory during the walk")
	}
	if archive.Len() != 1024 { // one complete header and 512-byte body, no trailer
		t.Fatalf("archive length = %d, want 1024 without a success trailer", archive.Len())
	}
}

func TestCopyDirToPodShortSuccessfulExecIsIncomplete(t *testing.T) {
	src := t.TempDir()
	writeLargeTree(t, src)
	ops := &streamStageOps{onTarStdin: func(_ context.Context, stdin io.Reader) error {
		_, err := io.ReadFull(stdin, make([]byte, 64*1024))
		return err // an exec that returns success after reading only part of stdin
	}}
	if err := copyDirToPod(context.Background(), ops, "pod", "stage", src, "/dst"); !errors.Is(err, errArchiveIncomplete) {
		t.Fatalf("copyDirToPod error = %v, want incomplete archive", err)
	}
}

func TestCopyDirToPodRequiresPodAcknowledgement(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "file"), []byte("contents"), 0o644); err != nil {
		t.Fatal(err)
	}
	ops := &streamStageOps{
		onTarStdin: func(_ context.Context, stdin io.Reader) error {
			_, err := io.Copy(io.Discard, stdin)
			return err
		},
		omitAck: true,
	}
	if err := copyDirToPod(context.Background(), ops, "pod", "stage", src, "/dst"); err == nil || !strings.Contains(err.Error(), "did not acknowledge") {
		t.Fatalf("copyDirToPod error = %v, want missing pod acknowledgement", err)
	}
}

func TestCopyDirToPodAcceptsFirstTarTrailerBlock(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "file"), bytes.Repeat([]byte("x"), 512), 0o644); err != nil {
		t.Fatal(err)
	}
	ops := &streamStageOps{onTarStdin: func(_ context.Context, stdin io.Reader) error {
		// Header, 512-byte body, and the first zero trailer block. The tar
		// writer can still be blocked writing its second trailer block.
		_, err := io.CopyN(io.Discard, stdin, 3*512)
		return err
	}}
	if err := copyDirToPod(context.Background(), ops, "pod", "stage", src, "/dst"); err != nil {
		t.Fatalf("copyDirToPod: %v", err)
	}
}

func TestStreamArchiveProducerFailureIsReturnedAndConsumerSeesError(t *testing.T) {
	produceErr := errors.New("walk failed")
	extractErr := errors.New("tar: unexpected EOF")
	var readErr error
	err := streamArchive(
		func(w io.Writer, _ func()) error {
			_, _ = w.Write([]byte("partial"))
			return produceErr
		},
		func(r io.Reader) error {
			_, readErr = io.ReadAll(r)
			return extractErr // the extractor's own report of the truncated stream
		})
	if !errors.Is(err, produceErr) || errors.Is(err, extractErr) {
		t.Fatalf("streamArchive error = %v, want the producer error %v instead of the consumer's", err, produceErr)
	}
	if !errors.Is(readErr, produceErr) {
		t.Fatalf("consumer read error = %v, want the producer error", readErr)
	}
}

func TestStreamArchiveConsumerStopsEarlyUnblocksProducer(t *testing.T) {
	var writeErr error
	returned := false
	err := streamArchive(
		func(w io.Writer, _ func()) error {
			defer func() { returned = true }()
			buf := make([]byte, 32*1024)
			for {
				if _, err := w.Write(buf); err != nil {
					writeErr = err
					return err
				}
			}
		},
		func(r io.Reader) error {
			_, err := io.ReadFull(r, make([]byte, 1024))
			return err // returns nil without draining the stream
		})
	if !errors.Is(err, errArchiveIncomplete) {
		t.Fatalf("streamArchive error = %v, want incomplete archive", err)
	}
	if !returned {
		t.Fatal("streamArchive returned while the producer was still running")
	}
	if !errors.Is(writeErr, errArchiveConsumerDone) {
		t.Fatalf("producer write error = %v, want errArchiveConsumerDone", writeErr)
	}
}

func TestStreamArchiveConsumerPanicReleasesProducer(t *testing.T) {
	producerDone := make(chan struct{})
	func() {
		defer func() {
			if recovered := recover(); recovered != "consumer panic" {
				t.Errorf("recovered %v, want consumer panic", recovered)
			}
		}()
		_ = streamArchive(
			func(w io.Writer, _ func()) error {
				defer close(producerDone)
				for {
					if _, err := w.Write(make([]byte, 32*1024)); err != nil {
						return err
					}
				}
			},
			func(r io.Reader) error {
				if _, err := io.ReadFull(r, make([]byte, 1024)); err != nil {
					return err
				}
				panic("consumer panic")
			})
	}()
	select {
	case <-producerDone:
	case <-time.After(10 * time.Second):
		t.Fatal("producer remained blocked after consumer panic")
	}
}

func TestStageFilesProjectsScopedStoreFilesOutsideWorkDir(t *testing.T) {
	cityRoot := t.TempDir()
	storeRoot := filepath.Join(cityRoot, "rigs", "team")
	beadsDir := filepath.Join(storeRoot, ".beads")
	if err := os.MkdirAll(beadsDir, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", beadsDir, err)
	}
	for name, body := range map[string]string{
		"metadata.json": `{"dolt_database":"team"}`,
		"identity.toml": `id = "team-project"`,
		"config.yaml":   "issue_prefix: tm\n",
		"secret.db":     "not part of the identity",
	} {
		if err := os.WriteFile(filepath.Join(beadsDir, name), []byte(body), 0o644); err != nil {
			t.Fatalf("WriteFile(%q): %v", name, err)
		}
	}
	worktree := filepath.Join(cityRoot, ".gc", "worktrees", "team", "worker")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatalf("MkdirAll(%q): %v", worktree, err)
	}

	ops := newCapturingStageOps()
	if _, err := stageFiles(context.Background(), ops, "gc-worktree", runtime.Config{
		WorkDir: worktree,
		Env:     map[string]string{"GC_CITY": cityRoot, "GC_STORE_ROOT": storeRoot, "GC_BEADS_PROJECT_ID": "team-project"},
	}, cityRoot, io.Discard); err != nil {
		t.Fatalf("stageFiles: %v", err)
	}
	for name, want := range map[string]string{
		"metadata.json": `{"dolt_database":"team"}`,
		"identity.toml": `id = "team-project"`,
		"config.yaml":   "issue_prefix: tm\n",
	} {
		if got := ops.files["/workspace/rigs/team/.beads/"+name]; got != want {
			t.Errorf("staged %s = %q, want %q", name, got, want)
		}
	}
	if _, ok := ops.files["/workspace/rigs/team/.beads/secret.db"]; ok {
		t.Error("staged a store file outside the identity set")
	}
}

func TestStageFilesLeavesStoreFilesToWorkDirAndNonHostedScopes(t *testing.T) {
	cityRoot := t.TempDir()
	storeRoot := filepath.Join(cityRoot, "rigs", "team")
	if err := os.MkdirAll(filepath.Join(storeRoot, ".beads"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(storeRoot, ".beads", "metadata.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	worktree := filepath.Join(cityRoot, ".gc", "worktrees", "team", "worker")
	if err := os.MkdirAll(worktree, 0o755); err != nil {
		t.Fatal(err)
	}
	ops := newCapturingStageOps()
	if _, err := stageFiles(context.Background(), ops, "gc-local", runtime.Config{
		WorkDir: worktree,
		Env:     map[string]string{"GC_CITY": cityRoot, "GC_STORE_ROOT": storeRoot},
	}, cityRoot, io.Discard); err != nil {
		t.Fatalf("stageFiles: %v", err)
	}
	if _, ok := ops.files["/workspace/rigs/team/.beads/metadata.json"]; ok {
		t.Error("staged store files for a session with no hosted identity")
	}
}
