package main

import (
	"fmt"
	"os"
	"strings"

	"github.com/gastownhall/gascity/internal/config"
	"github.com/gastownhall/gascity/internal/runtime/registry"
)

// Default legs of the hybrid session provider, used when the matching
// [session.hybrid] key is empty.
const (
	hybridDefaultLocalLeg  = "tmux"
	hybridDefaultRemoteLeg = "k8s"
)

// hybridLeg is one effective leg of the hybrid session provider: its
// [session.hybrid] key, the runtime name the registry is asked for, and
// whether the operator set it.
type hybridLeg struct {
	key        string // "local" or "remote"
	name       string // configured value verbatim, else the default
	configured bool
}

// hybridLegs returns the effective legs, remote first: the order the v2
// latch reports them in. It never validates; callers that run before
// construction (readiness, the v2 latch, provider swap) must tolerate
// invalid names.
func hybridLegs(sc config.SessionConfig) (remote, local hybridLeg) {
	remote = hybridLeg{key: "remote", name: hybridDefaultRemoteLeg}
	if sc.Hybrid.Remote != "" {
		remote.name, remote.configured = sc.Hybrid.Remote, true
	}
	local = hybridLeg{key: "local", name: hybridDefaultLocalLeg}
	if sc.Hybrid.Local != "" {
		local.name, local.configured = sc.Hybrid.Local, true
	}
	return remote, local
}

// validateHybridLegs checks both effective legs against reg before any
// provider is built. A leg must be a name reg resolves (an exact or prefix
// registration, never the tmux fallback), must not be "hybrid" or carry
// surrounding whitespace, and the two legs must differ.
func validateHybridLegs(reg *registry.Registry, sc config.SessionConfig) error {
	remote, local := hybridLegs(sc)
	for _, leg := range []hybridLeg{local, remote} {
		if err := validateHybridLeg(reg, leg); err != nil {
			return err
		}
	}
	if local.name == remote.name {
		return fmt.Errorf("[session.hybrid] local = %q and remote = %q name the same runtime: the legs must differ", local.name, remote.name)
	}
	return nil
}

func validateHybridLeg(reg *registry.Registry, leg hybridLeg) error {
	var reason string
	switch {
	case leg.name != strings.TrimSpace(leg.name):
		reason = "the name has surrounding whitespace: remove it"
	case leg.name == "hybrid":
		reason = "hybrid cannot be its own leg"
	case !reg.Resolves(leg.name):
		reason = "not a builtin session runtime (pack-declared [runtimes.<name>] runtimes are not supported as hybrid legs)"
	default:
		return nil
	}
	return fmt.Errorf("[session.hybrid] %s = %q: %s", leg.key, leg.name, reason)
}

// hybridRemotePattern returns the substring that routes a hybrid session to
// its remote leg: GC_HYBRID_REMOTE_MATCH when it is set and non-empty, else
// [session] remote_match. An empty result routes every session local.
func hybridRemotePattern(sc config.SessionConfig) string {
	if v := os.Getenv("GC_HYBRID_REMOTE_MATCH"); v != "" {
		return v
	}
	return sc.RemoteMatch
}

// hybridRoutesRemote reports whether the hybrid provider sends the session
// named name to its remote leg under pattern (see hybridRemotePattern). The
// hybrid router (newHybridProvider) and the per-session environment
// (resolveTemplate) both use it, so a session's environment always matches
// the leg it runs on.
func hybridRoutesRemote(pattern, name string) bool {
	return pattern != "" && strings.Contains(name, pattern)
}

// hybridSessionLegName returns the runtime name of the leg the hybrid
// provider configured by sc routes the session named name to.
func hybridSessionLegName(sc config.SessionConfig, name string) string {
	remote, local := hybridLegs(sc)
	if hybridRoutesRemote(hybridRemotePattern(sc), name) {
		return remote.name
	}
	return local.name
}
