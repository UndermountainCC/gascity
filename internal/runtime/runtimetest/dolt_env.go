package runtimetest

// WithheldManagedDoltEnv returns the Dolt keys of a session env whose
// gc-managed local port the controller withheld, so the session's host-local
// bd follows the scope's .beads/dolt-server.port mirror across a managed Dolt
// restart onto a new port (gastownhall/gascity#1656).
//
// It is the contract between the two halves of that withhold: cmd/gc asserts
// that a managed-direct session env carries exactly these values, and every
// runtime adapter that rebuilds a session's Dolt target for a process off the
// controller host (the k8s pod projection, the t3bridge thread env) is tested
// against them. Host, port and socket are empty, GC_DOLT_MANAGED_LOCAL marks
// the target as the gc-managed local server (an empty port alone also means a
// scope without Dolt or a failed resolution), and the shared-server pin keeps
// bd off ~/.beads/shared-server once no env port outranks it.
func WithheldManagedDoltEnv() map[string]string {
	return map[string]string{
		"GC_DOLT_HOST":             "",
		"GC_DOLT_PORT":             "",
		"GC_DOLT_MANAGED_LOCAL":    "1",
		"BEADS_DOLT_SERVER_HOST":   "",
		"BEADS_DOLT_SERVER_PORT":   "",
		"BEADS_DOLT_SERVER_SOCKET": "",
		"BEADS_DOLT_PORT":          "",
		"BEADS_DOLT_SHARED_SERVER": "0",
		"BD_DOLT_SHARED_SERVER":    "false",
	}
}

// LocalOnlyDoltEnv returns the Dolt keys of a pod-capable session env whose
// scope is a Dolt store that only the controller host can reach: bd owns the
// server (a proxied-server scope, or a direct-local one), so the projection
// carries no host and no port, and GC_DOLT_LOCAL_ONLY=1 says this is a Dolt
// store rather than a scope without Dolt. Unlike GC_DOLT_MANAGED_LOCAL, there
// is no gc-managed in-cluster service to stand in for it, so a runtime adapter
// that rebuilds the target off the controller host needs an endpoint the
// operator configured for it.
//
// cmd/gc asserts a pod-capable session env of such a scope carries exactly
// these values; the k8s pod projection is tested against them.
func LocalOnlyDoltEnv() map[string]string {
	return map[string]string{
		"GC_DOLT_HOST":             "",
		"GC_DOLT_PORT":             "",
		"GC_DOLT_MANAGED_LOCAL":    "",
		"GC_DOLT_LOCAL_ONLY":       "1",
		"BEADS_DOLT_SERVER_PORT":   "",
		"BEADS_DOLT_SERVER_SOCKET": "",
	}
}
