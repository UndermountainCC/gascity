package runtime

// ObservationScopeProvider is an optional extension for runtimes whose
// observation reads are remote round trips (k8s: a pod list and a pod exec
// through the API server, seconds each). While a scope is open, the runtime
// may answer repeated reads of a running session from one batched read of
// that session instead of one round trip per read. Outside every scope, each
// read goes to the runtime as it would without this extension.
//
// What a scope may serve is the runtime's to document; it must never serve a
// negative or failed read, so "not running" and "could not tell" are always
// read from the runtime itself. A runtime that implements it also drops what
// it kept for a session whenever gc changes that session (start, stop,
// relaunch, input, metadata writes).
//
// Composites do not implement it: [OpenObservationScope] walks their
// [BackendsProvider] backends, and [ForgetObservation] follows the session's
// route ([ResolveBackend]). A wrapper around one runtime forwards both
// methods.
type ObservationScopeProvider interface {
	// OpenObservationScope opens a scope and returns the function that
	// closes it. Scopes nest: the runtime serves batched reads while any
	// scope is open, and forgets them all when the last one closes.
	OpenObservationScope() (closeScope func())
	// ForgetObservation drops what the runtime kept for session name, so
	// its next read goes to the runtime.
	ForgetObservation(name string)
}

// OpenObservationScope opens an observation scope on every runtime under sp
// that keeps one ([ObservationScopeProvider]), walking nested composites
// through [BackendsProvider], and returns the function that closes them all.
// It is safe on a nil sp and on a provider with no such runtime, where the
// returned function does nothing.
func OpenObservationScope(sp Provider) (closeScope func()) {
	var closers []func()
	openObservationScopes(sp, &closers)
	return func() {
		for i := len(closers) - 1; i >= 0; i-- {
			closers[i]()
		}
	}
}

func openObservationScopes(sp Provider, closers *[]func()) {
	if sp == nil {
		return
	}
	if scoped, ok := sp.(ObservationScopeProvider); ok {
		*closers = append(*closers, scoped.OpenObservationScope())
		return
	}
	if composite, ok := sp.(BackendsProvider); ok {
		for _, backend := range composite.Backends() {
			openObservationScopes(backend.Provider, closers)
		}
	}
}

// ForgetObservation drops what the runtime serving session name kept for it
// inside an open observation scope ([ObservationScopeProvider]), so the next
// read of name goes to the runtime. It does nothing when that runtime keeps
// no such reads.
func ForgetObservation(sp Provider, name string) {
	if sp == nil || name == "" {
		return
	}
	leaf, _, _ := ResolveBackend(sp, name)
	if scoped, ok := leaf.(ObservationScopeProvider); ok {
		scoped.ForgetObservation(name)
	}
}
