# Native Kubernetes session provider

The native provider's default agent Pods must satisfy Restricted Pod Security:
run as non-root, disable privilege escalation, drop all capabilities, and use
the RuntimeDefault seccomp profile. Leave UID, primary GID, and `fsGroup`
unset unless the city config or operator explicitly supplies them. Gas City does
not allocate UIDs; Kubernetes admission may assign one.

The agent image uses numeric `1001:0` as its non-root fallback. Writable image
paths use group 0 with group permissions matching the owner permissions. When
`[session.k8s] run_as_group` or `GC_K8S_RUN_AS_GROUP` selects a nonzero primary
GID, preserve that GID and add supplementary GID 0 so HOME and prebaked
workspace remain writable. Preserve any configured `fsGroup`; staged `emptyDir`
workspaces need it or a cluster-assigned `fsGroup` so kubelet applies writable
volume ownership. Do not make directories world-writable or add runtime chown to
the normal non-legacy path.

`LINUX_USERNAME` is a compatibility exception: its existing startup path needs
UID 0 for account creation, sudoers setup, ownership changes, and `su`. Keep
standalone use intact, but reject it when any UID, GID, or `fsGroup` is
explicitly configured through TOML or `GC_K8S_*` environment overrides. Do not
describe those Pods as Restricted-compatible.

## Pod bd against a bd-owned Dolt scope

A bd-owned scope (`GC_DOLT_LOCAL_ONLY=1`: proxied-server or direct-local) is
reached from a pod only through the configured `GC_K8S_DOLT_HOST/PORT`, so the
pod's bd must run in plain server mode. Before bd first reads it,
`initBeadsInPod` rewrites the pod's copy of `.beads/metadata.json` from
`dolt_mode=proxied-server` to `server`; never edit the controller's file. bd
reads only `BEADS_DOLT_SERVER_USER` and `BEADS_DOLT_PASSWORD`, and with no user
it logs in as root with no password. A `secret_env` projection of
`GC_DOLT_USER`/`GC_DOLT_PASSWORD` is therefore duplicated under the bd names as
another `secretKeyRef`, never a plain value, and a projected name drops the
plain controller value. Refuse such a pod with
`ErrPodDoltCredentialsUnconfigured` when it would get no Dolt user, before
`Start` touches any existing Pod.

## What a copy into a pod leaves out

Every directory streamed into a pod (`copyDirToPodInternal`) leaves out each
`.beads/dolt` subtree, at any depth: Dolt server data, its logs, and its user
and grant store (`.doltcfg/privileges.db`). A pod reaches Dolt only over the
network. Keep the rest of `.beads`, because `initBeadsInPod` needs
`metadata.json`, the project identity, and `config.yaml` at the store root.

The city template copy into `/tmp/city-src` (`initCityInPod`) also leaves out:

- `.dolt-backup` (bd backups of every database) and `.dolt` at the city root;
- the whole `.gc` runtime root, except `cityTemplateKeptRuntimePaths`
  (`.gc/cache`, `.gc/system`, `.gc/site.toml`);
- stray backups, files or directories at any depth whose base name matches
  `cityTemplateBackupGlobs`: `.respaldo-*`, `*.bak`, `*.bak.*`, `*.bak-*`,
  `.local.*`. Keep the globs narrow so look-alikes such as `bakery.toml` or
  `city.local.toml` still reach the pod; before widening one, check that no
  file gc or a pack reads from a city dir matches it.

`gc init --from` never copies `.gc` or any `.beads` into the pod's city
(`initFromSkip` in `cmd/gc/cmd_init.go`). Change the rule in `staging.go`
(`skipPodDoltState`, `skipCityTemplateState`) and nowhere else; the
`TestInitCityInPodLeavesOutDoltAndRuntimeState` and
`TestInitCityInPodLeavesOutStrayBackups` tests pin it. Each start logs
the template payload (`gc: k8s: copied city template ...: N entries, B bytes`).
