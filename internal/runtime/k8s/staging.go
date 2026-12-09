package k8s

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gastownhall/gascity/internal/beads/contract"
	"github.com/gastownhall/gascity/internal/citylayout"
	"github.com/gastownhall/gascity/internal/runtime"
)

// stageFiles copies overlay, copy_files, and rig workdir into the pod via the
// init container, then signals it to exit. Copies extract in place, so a
// failed copy is returned before that signal: the pod may hold a partial tree,
// and the caller deletes it. The result is true only when a real non-city
// workdir directory completed its dedicated streamed copy. A workdir or
// copy_files source that cannot be stat'ed is skipped silently, whatever the
// error (absent, permission denied, symlink loop), and so is a workdir that is
// not a directory. An overlay dir is skipped only when absent; any other stat
// error, or a non-directory, fails staging.
func stageFiles(ctx context.Context, ops k8sOps, podName string, cfg runtime.Config, ctrlCity string, warn io.Writer) (bool, error) {
	// Wait for init container to be running (up to 60s).
	if err := waitForInitContainer(ctx, ops, podName, 60*time.Second); err != nil {
		return false, err
	}

	// Wait for exec endpoint to be ready. The kubelet reports Running
	// before the CRI exec handler is set up, so we poll a trivial command.
	if err := waitForExecReady(ctx, ops, podName, 120*time.Second); err != nil {
		return false, err
	}

	// Copy the workdir to the same normalized pod path used by the pod spec
	// and agent command.
	workDirCity := strings.TrimSpace(ctrlCity)
	if workDirCity == "" {
		workDirCity = controllerCityPath(cfg.Env)
	}
	podWorkDir := projectedPodWorkDirForCity(workDirCity, cfg.WorkDir)
	workDirStaged := false
	workDirIsCityRoot := ctrlCity != "" && filepath.Clean(cfg.WorkDir) == filepath.Clean(ctrlCity)
	if cfg.WorkDir != "" && !workDirIsCityRoot {
		stats, err := copyDirToPodInternal(ctx, ops, podName, "stage", cfg.WorkDir, podWorkDir, nil)
		if err != nil {
			return false, fmt.Errorf("staging workdir %s to %s: %w", cfg.WorkDir, podWorkDir, err)
		}
		workDirStaged = stats.Copied
	}

	if err := stageScopedStoreFiles(ctx, ops, podName, cfg, ctrlCity, podWorkDir); err != nil {
		return false, err
	}

	if err := stageProviderOverlaysToPod(ctx, ops, podName, cfg, podWorkDir, warn); err != nil {
		return false, err
	}

	// Copy each copy_files entry.
	for _, entry := range cfg.CopyFiles {
		dst := "/workspace"
		if entry.RelDst != "" {
			dst = "/workspace/" + entry.RelDst
		}
		if err := copyToPod(ctx, ops, podName, "stage", entry.Src, dst); err != nil {
			return false, fmt.Errorf("staging copy_file %s → %s: %w", entry.Src, dst, err)
		}
	}

	// Mirror .gc/ into city volume when GC_CITY differs from work_dir.
	if ctrlCity != "" && ctrlCity != cfg.WorkDir {
		_, _ = ops.execInPod(ctx, podName, "stage",
			[]string{"sh", "-c", "cp -a /workspace/.gc /city-stage/.gc 2>/dev/null || true"}, nil)
	}

	// Signal init container to exit.
	_, err := ops.execInPod(ctx, podName, "stage",
		[]string{"touch", "/workspace/.gc-ready"}, nil)
	if err != nil {
		return false, err
	}
	return workDirStaged, nil
}

// relativeCityWorkDir returns the normalized city-relative path only when
// workDir is a strict descendant of ctrlCity. Cleaning before filepath.Rel
// avoids treating shared-prefix siblings as nested city paths.
func relativeCityWorkDir(ctrlCity, workDir string) (string, bool) {
	if ctrlCity == "" || workDir == "" {
		return "", false
	}
	rel, err := filepath.Rel(filepath.Clean(ctrlCity), filepath.Clean(workDir))
	if err != nil || rel == "." || filepath.IsAbs(rel) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// cityTemplateSkipRel authorizes omission only after the dedicated workdir
// copy completed. The city template must retain the path for skipped sources.
func cityTemplateSkipRel(workDirStaged bool, ctrlCity, workDir string) string {
	if !workDirStaged {
		return ""
	}
	rel, ok := relativeCityWorkDir(ctrlCity, workDir)
	if !ok {
		return ""
	}
	return rel
}

func stageProviderOverlaysToPod(ctx context.Context, ops k8sOps, podName string, cfg runtime.Config, podWorkDir string, warn io.Writer) error {
	if len(cfg.PackOverlayDirs) == 0 && cfg.OverlayDir == "" {
		return nil
	}
	if podWorkDir == "" {
		podWorkDir = "/workspace"
	}

	stageDir, err := os.MkdirTemp("", "gc-k8s-overlays-")
	if err != nil {
		return fmt.Errorf("preparing provider overlays: %w", err)
	}
	defer os.RemoveAll(stageDir) //nolint:errcheck

	seedExistingInstructions(cfg.WorkDir, stageDir, warn)
	providers := runtime.EffectiveOverlayProviderNames(cfg)
	for _, od := range cfg.PackOverlayDirs {
		if err := stageProviderOverlay(od, stageDir, providers, "pack overlay", warn); err != nil {
			return err
		}
	}
	if cfg.OverlayDir != "" {
		if err := stageProviderOverlay(cfg.OverlayDir, stageDir, providers, "overlay", warn); err != nil {
			return err
		}
	}
	if err := copyDirToPod(ctx, ops, podName, "stage", stageDir, podWorkDir); err != nil {
		return fmt.Errorf("staging provider overlays: %w", err)
	}
	return nil
}

func seedExistingInstructions(workDir, stageDir string, warn io.Writer) {
	if workDir == "" {
		return
	}
	src := filepath.Join(workDir, "AGENTS.md")
	if _, err := os.Stat(src); os.IsNotExist(err) {
		return
	} else if err != nil {
		fmt.Fprintf(warn, "gc: warning: checking existing AGENTS.md: %v\n", err) //nolint:errcheck
		return
	}
	if err := runtime.StagePath(src, filepath.Join(stageDir, "AGENTS.md")); err != nil {
		fmt.Fprintf(warn, "gc: warning: preserving existing AGENTS.md: %v\n", err) //nolint:errcheck
	}
}

func stageProviderOverlay(srcDir, dstDir string, providers []string, label string, warn io.Writer) error {
	var warnings bytes.Buffer
	if err := runtime.StageProviderOverlayDir(srcDir, dstDir, providers, &warnings); err != nil {
		return fmt.Errorf("staging %s %s: %w", label, srcDir, err)
	}
	if warnings.Len() > 0 {
		fmt.Fprintf(warn, "gc: warning: staging %s %s: %s\n", label, srcDir, strings.TrimSpace(warnings.String())) //nolint:errcheck
	}
	return nil
}

// waitForInitContainer waits for the init container to be running.
func waitForInitContainer(ctx context.Context, ops k8sOps, podName string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		pod, err := ops.getPod(ctx, podName)
		if err != nil {
			time.Sleep(time.Second)
			continue
		}
		if len(pod.Status.InitContainerStatuses) > 0 {
			state := pod.Status.InitContainerStatuses[0].State
			if state.Running != nil {
				return nil
			}
			if state.Terminated != nil {
				// Already finished (shouldn't happen since it waits for sentinel).
				return nil
			}
		}
		time.Sleep(time.Second)
	}
	return fmt.Errorf("init container not running in pod %s after %s", podName, timeout)
}

// waitForExecReady polls exec with a trivial command until it succeeds.
// The kubelet reports a container as Running before the CRI exec handler
// (SPDY) is fully set up, causing "container not found" errors if we
// exec too early. This is especially common on K3s with containerd.
func waitForExecReady(ctx context.Context, ops k8sOps, podName string, timeout time.Duration) error {
	const container = "stage"

	deadline := time.Now().Add(timeout)
	var lastErr error
	for time.Now().Before(deadline) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		_, err := ops.execInPod(ctx, podName, container, []string{"true"}, nil)
		if err == nil {
			return nil
		}
		lastErr = err
		if err := ctx.Err(); err != nil {
			return err
		}

		delay := 500 * time.Millisecond
		if remaining := time.Until(deadline); remaining < delay {
			delay = remaining
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
	}
	if lastErr != nil {
		return fmt.Errorf("exec not ready in %s/%s after %s: %w", podName, container, timeout, lastErr)
	}
	return fmt.Errorf("exec not ready in %s/%s after %s", podName, container, timeout)
}

// Pod copy rule. Every directory streamed into a pod leaves out Dolt server
// state: a pod reaches Dolt over the network through the configured endpoint,
// never through a copied data dir, and a .beads/dolt tree holds the host
// server's databases, its logs, and its user and grant store
// (.doltcfg/privileges.db, with password hashes). The city template copy made
// by initCityInPod also leaves out the controller's runtime state; see
// skipCityTemplateState.

// podCopySkip reports whether a directory copy into a pod leaves out rel, a
// path relative to the copied root. isDir reports whether rel is a directory
// (not a symlink to one); a skipped directory is left out with its subtree.
type podCopySkip func(rel string, isDir bool) bool

// skipPodDoltState leaves out every .beads/dolt subtree, at any depth: the
// city store and each rig store. The rest of .beads stays: initBeadsInPod reads
// metadata.json, the project identity, and config.yaml at the store root.
func skipPodDoltState(rel string, _ bool) bool {
	parts := strings.Split(filepath.ToSlash(rel), "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == ".beads" && parts[i+1] == "dolt" {
			return true
		}
	}
	return false
}

// cityTemplateKeptRuntimePaths is what the city template keeps of the
// controller's .gc runtime root, as slash-separated city-relative paths. gc
// init --from never copies .gc into the pod's city (initFromSkip in
// cmd/gc/cmd_init.go), so the template needs only what loading its city.toml
// can read: fetched pack and include sources, system packs, and the site
// binding. Everything else under .gc (runtime/ traces, events and usage logs,
// services, agents, locks, nudges) is controller state.
var cityTemplateKeptRuntimePaths = []string{
	citylayout.CacheRoot,
	citylayout.SystemRoot,
	citylayout.RuntimeRoot + "/site.toml",
}

// cityTemplateBackupGlobs are base-name globs (filepath.Match syntax) for the
// stray backups people and tools leave in a city dir: .respaldo-* copies,
// *.bak files with or without a suffix after a dot or dash, and .local.*
// leftovers. The city template copy leaves out a file or directory whose base
// name matches one, at any depth, so nobody's leftovers reach pods through gc
// init --from. The globs stay narrow: "bakery.toml", "review.baking.toml" and
// "city.local.toml" are kept. The only matching file gc or a pack reads back
// is the core pack's jsonl-export state backup, under .gc/runtime, which the
// copy leaves out anyway.
var cityTemplateBackupGlobs = []string{
	".respaldo-*",
	"*.bak",
	"*.bak.*",
	"*.bak-*",
	".local.*",
}

// isCityTemplateBackup reports whether base matches a cityTemplateBackupGlobs
// entry. The globs are well formed (TestCityTemplateBackupGlobsAreValid), so
// filepath.Match never reports an error for them.
func isCityTemplateBackup(base string) bool {
	for _, glob := range cityTemplateBackupGlobs {
		if ok, err := filepath.Match(glob, base); err == nil && ok {
			return true
		}
	}
	return false
}

// skipCityTemplateState is the rule for the city template copy into
// /tmp/city-src. Besides Dolt server state at any depth (skipPodDoltState), it
// leaves out stray backups at any depth (cityTemplateBackupGlobs), the city's
// bd backup artifacts (.dolt-backup, a copy of every bead database), Dolt's
// global config dir (.dolt), and the .gc runtime root except
// cityTemplateKeptRuntimePaths.
func skipCityTemplateState(rel string, isDir bool) bool {
	if skipPodDoltState(rel, isDir) {
		return true
	}
	if isCityTemplateBackup(filepath.Base(rel)) {
		return true
	}
	slashRel := filepath.ToSlash(rel)
	top, rest, _ := strings.Cut(slashRel, "/")
	switch top {
	case ".dolt-backup", ".dolt":
		return true
	case citylayout.RuntimeRoot:
		if rest == "" {
			return false
		}
		for _, keep := range cityTemplateKeptRuntimePaths {
			if slashRel == keep || strings.HasPrefix(slashRel, keep+"/") {
				return false
			}
		}
		return true
	}
	return false
}

// skipExactSubtree extends skip to leave out the exact normalized relative
// subtree skipRel too. An empty skipRel adds nothing.
func skipExactSubtree(skip podCopySkip, skipRel string) podCopySkip {
	if skipRel == "" {
		return skip
	}
	return func(rel string, isDir bool) bool {
		return rel == skipRel || (skip != nil && skip(rel, isDir))
	}
}

// podCopyStats describes one directory copy into a pod.
type podCopyStats struct {
	// Copied is true only when the source was a directory and the pod
	// acknowledged the streamed copy.
	Copied bool
	// Entries counts the tar entries streamed: files, directories and
	// dereferenced symlinks.
	Entries int
	// Bytes counts the tar stream bytes written, headers and padding included.
	Bytes int64
}

// copyDirToPod copies a local directory into the pod via tar-based exec,
// leaving out Dolt server state (skipPodDoltState).
func copyDirToPod(ctx context.Context, ops k8sOps, podName, container, srcDir, dstDir string) error {
	_, err := copyDirToPodInternal(ctx, ops, podName, container, srcDir, dstDir, nil)
	return err
}

// copyDirToPodInternal streams srcDir into dstDir in the pod, leaving out what
// skipPodDoltState or skip selects. A source that is not a directory is
// skipped silently and reported with Copied false.
func copyDirToPodInternal(ctx context.Context, ops k8sOps, podName, container, srcDir, dstDir string, skip podCopySkip) (podCopyStats, error) {
	var stats podCopyStats
	info, err := os.Stat(srcDir)
	if err != nil || !info.IsDir() {
		return stats, nil // skip silently if not a directory
	}

	// Create destination directory in the pod.
	_, _ = ops.execInPod(ctx, podName, container,
		[]string{"mkdir", "-p", dstDir}, nil)

	// Stream the tar archive of the source directory straight into the pod's
	// tar extractor so the archive is never held in memory.
	err = streamArchive(
		func(w io.Writer, entriesComplete func()) error {
			cw := &countingWriter{w: w}
			entries, err := tarDirWithSkip(srcDir, podCopySkipWithDoltState(skip), cw, entriesComplete)
			stats.Entries, stats.Bytes = entries, cw.n
			if err != nil {
				return fmt.Errorf("creating tar of %s: %w", srcDir, err)
			}
			return nil
		},
		func(r io.Reader) error {
			output, execErr := ops.execInPod(ctx, podName, container, tarExtractCommand(dstDir), r)
			if execErr != nil {
				return execErr
			}
			if strings.TrimSpace(output) != archiveExtractAck {
				return errors.New("pod tar extraction did not acknowledge completion")
			}
			return nil
		})
	if err != nil {
		return stats, fmt.Errorf("copying directory %s to pod %s:%s: %w", srcDir, podName, dstDir, err)
	}
	stats.Copied = true
	return stats, nil
}

// podCopySkipWithDoltState adds skipPodDoltState to skip.
func podCopySkipWithDoltState(skip podCopySkip) podCopySkip {
	if skip == nil {
		return skipPodDoltState
	}
	return func(rel string, isDir bool) bool {
		return skipPodDoltState(rel, isDir) || skip(rel, isDir)
	}
}

// countingWriter counts the bytes written through it.
type countingWriter struct {
	w io.Writer
	n int64
}

func (c *countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

func validateSkipRel(skipRel string) (string, error) {
	if skipRel == "" {
		return "", nil
	}
	cleaned := filepath.Clean(skipRel)
	if filepath.IsAbs(skipRel) || filepath.VolumeName(skipRel) != "" || cleaned != skipRel || cleaned == "." || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("invalid relative subtree %q", skipRel)
	}
	return cleaned, nil
}

var (
	// errArchiveConsumerDone is delivered to the producer once the consumer
	// returns, so a producer still writing unblocks and stops.
	errArchiveConsumerDone = errors.New("archive consumer finished")
	errArchiveIncomplete   = errors.New("tar archive upload incomplete")
)

const archiveExtractAck = "gc-stage-ok"

func tarExtractCommand(dstDir string) []string {
	return []string{"sh", "-c", `tar xf - -C "$1" && printf '%s\n' "$2"`, "sh", dstDir, archiveExtractAck}
}

// streamArchive pipes what produce writes into consume without buffering the
// whole archive. Memory stays bounded because the pipe is unbuffered: produce
// blocks until consume reads. Once consume returns, it closes the pipe and
// waits for the producer. The pod transport itself may still block before
// consume returns if the remote side stops reading.
//
// A producer failure is returned in preference to the consumer's error, which
// may be caused by the truncated stream. If the consumer returns success before
// the producer finishes the entries, the upload is incomplete. A tar extractor
// may stop reading after the first zero trailer block, so completing the walk
// (rather than writing every trailer byte) is the success boundary.
func streamArchive(produce func(io.Writer, func()) error, consume func(io.Reader) error) error {
	pr, pw := io.Pipe()
	type producerResult struct {
		err             error
		entriesComplete bool
	}
	produced := make(chan producerResult, 1)
	go func() {
		entriesComplete := false
		err := produce(pw, func() { entriesComplete = true })
		_ = pw.CloseWithError(err) // nil closes with io.EOF
		produced <- producerResult{err: err, entriesComplete: entriesComplete}
	}()

	defer pr.CloseWithError(errArchiveConsumerDone) // also release the producer if consume panics
	consumeErr := consume(pr)
	_ = pr.CloseWithError(errArchiveConsumerDone)
	result := <-produced

	if result.err != nil && !errors.Is(result.err, errArchiveConsumerDone) {
		return result.err
	}
	if consumeErr != nil {
		return consumeErr
	}
	if !result.entriesComplete {
		return errArchiveIncomplete
	}
	return nil
}

// copyToPod copies a single file or directory to the pod.
// stageScopedStoreFiles copies a hosted store's identity files into the pod when
// they would not otherwise arrive. A session's work directory can sit outside its
// store root, such as a managed worktree, and gc init never copies nested .beads
// state, yet startup verifies these files at the store root.
func stageScopedStoreFiles(ctx context.Context, ops k8sOps, podName string, cfg runtime.Config, ctrlCity, podWorkDir string) error {
	storeRoot := strings.TrimSpace(cfg.Env["GC_STORE_ROOT"])
	if storeRoot == "" || strings.TrimSpace(cfg.Env["GC_BEADS_PROJECT_ID"]) == "" {
		return nil
	}
	storeRoot = filepath.Clean(storeRoot)
	if storeRoot == filepath.Clean(ctrlCity) || storeRoot == filepath.Clean(cfg.WorkDir) {
		return nil
	}
	podStoreRoot := projectedPodStoreRoot(cfg, podWorkDir)
	for _, rel := range []string{
		filepath.Join(".beads", "metadata.json"),
		contract.ProjectIdentityPath(""),
		filepath.Join(".beads", "config.yaml"),
	} {
		if err := copyToPod(ctx, ops, podName, "stage", filepath.Join(storeRoot, rel), filepath.Join(podStoreRoot, rel)); err != nil {
			return fmt.Errorf("staging store file %s: %w", rel, err)
		}
	}
	return nil
}

func copyToPod(ctx context.Context, ops k8sOps, podName, container, src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return nil // skip silently if source doesn't exist
	}

	if info.IsDir() {
		return copyDirToPod(ctx, ops, podName, container, src, dst)
	}

	// Single file: create parent dir, write via tar.
	parentDir := filepath.Dir(dst)
	_, _ = ops.execInPod(ctx, podName, container,
		[]string{"mkdir", "-p", parentDir}, nil)

	var buf bytes.Buffer
	if err := tarFile(src, info, filepath.Base(dst), &buf); err != nil {
		return fmt.Errorf("creating tar of %s: %w", src, err)
	}
	_, err = ops.execInPod(ctx, podName, container,
		[]string{"tar", "xf", "-", "-C", parentDir}, &buf)
	return err
}

// tarDir creates a tar archive of a directory's contents.
//
// The end-of-archive trailer is written only on success. Some tar extractors
// also accept a stream with no trailer, so callers must check the producer error.
func tarDir(dir string, w io.Writer) error {
	_, err := tarDirWithSkip(dir, nil, w, nil)
	return err
}

// tarDirWithSkip archives dir, leaving out what skip selects, and returns the
// number of entries written. onComplete runs once every entry is written,
// before the trailer.
func tarDirWithSkip(dir string, skip podCopySkip, w io.Writer, onComplete func()) (int, error) {
	tw := tar.NewWriter(w)
	entries, err := walkTarSkipping(dir, tw, skip)
	if err != nil {
		return entries, err
	}
	if onComplete != nil {
		onComplete()
	}
	return entries, tw.Close()
}

func walkTarSkipping(dir string, tw *tar.Writer, skip podCopySkip) (int, error) {
	entries := 0
	err := filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		if skip != nil && skip(rel, info.IsDir()) {
			// SkipDir only for a directory: returned for a file it would
			// drop the rest of the file's parent directory.
			if info.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}

		// Dereference symlinks: use the resolved path for both stat and open
		// to avoid TOCTOU issues if the symlink target changes.
		if info.Mode()&os.ModeSymlink != 0 {
			resolved, err := filepath.EvalSymlinks(path)
			if err != nil {
				return nil // skip broken symlinks
			}
			info, err = os.Stat(resolved)
			if err != nil {
				return nil
			}
			path = resolved
		}

		// Skip sockets and other special file types unsupported by tar.
		if info.Mode()&(os.ModeSocket|os.ModeNamedPipe|os.ModeDevice) != 0 {
			return nil
		}

		header, err := tar.FileInfoHeader(info, "")
		if err != nil {
			return err
		}
		header.Name = rel
		header.Uid = 0
		header.Gid = 0
		header.Uname = ""
		header.Gname = ""

		if err := tw.WriteHeader(header); err != nil {
			return err
		}
		entries++

		if info.IsDir() {
			return nil
		}

		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer func() { _ = f.Close() }()
		// Limit copy to declared header size to avoid "write too long" if
		// the file grew between stat and read (e.g., events.jsonl).
		_, err = io.CopyN(tw, f, header.Size)
		return err
	})
	return entries, err
}

// tarFile creates a tar archive containing a single file.
func tarFile(path string, info os.FileInfo, name string, w io.Writer) error {
	tw := tar.NewWriter(w)
	defer func() { _ = tw.Close() }()

	header, err := tar.FileInfoHeader(info, "")
	if err != nil {
		return err
	}
	header.Name = name
	header.Uid = 0
	header.Gid = 0
	header.Uname = ""
	header.Gname = ""

	if err := tw.WriteHeader(header); err != nil {
		return err
	}

	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(tw, f)
	return err
}
