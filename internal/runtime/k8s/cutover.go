package k8s

import (
	"context"
	"time"

	"github.com/gastownhall/gascity/internal/runtime"
)

// seamBackedProvider serves the legacy [runtime.Provider] through the
// de-conflated seams (via [runtime.NewProviderFromSeams]), passing SleepCapability
// through to the underlying *Provider. The early cut-over for the k8s provider.
//
// ExecProvider is not passed through: k8s's Exec (execInPod) is the connection
// the carrier drives over internally; no production caller type-asserts it.
//
// Stop, Interrupt, IsRunning, IsAttached(WithError) and GetLastActivity go
// straight to the underlying *Provider, as ObserveLivenessWithError does. The
// seam adapter re-resolves the box (Runtime.Open → IsRunning) and the
// attachment (Transport.Open → IsRunning again) before each of them: two pod
// execs, seconds each through a remote API server, that the raw calls do not
// need (see each method).
type seamBackedProvider struct {
	runtime.Provider
	raw *Provider
}

var (
	_ runtime.Provider                    = (*seamBackedProvider)(nil)
	_ runtime.LivenessObserverWithError   = (*seamBackedProvider)(nil)
	_ runtime.AttachmentObserverWithError = (*seamBackedProvider)(nil)
	_ runtime.SleepCapabilityProvider     = (*seamBackedProvider)(nil)
	_ runtime.RelaunchProvider            = (*seamBackedProvider)(nil)
	_ runtime.ListingAttestation          = (*seamBackedProvider)(nil)
	_ runtime.SharedListing               = (*seamBackedProvider)(nil)
	_ runtime.ObservationScopeProvider    = (*seamBackedProvider)(nil)
)

// NewSeamBacked constructs a k8s provider served through the seams.
func NewSeamBacked(opts ...Option) (runtime.Provider, error) {
	return NewSeamBackedWithConfig(PodSecurityConfig{}, nil, nil, opts...)
}

// NewSeamBackedWithConfig constructs a seam-backed K8s provider with optional
// pod-level UID, GID, and fsGroup values and the city's configured Secret
// projections from the city session config.
func NewSeamBackedWithConfig(config PodSecurityConfig, secretEnv []runtime.K8sSecretEnv, secretMounts []runtime.K8sSecretMount, opts ...Option) (runtime.Provider, error) {
	raw, err := NewProviderWithConfig(config, secretEnv, secretMounts)
	if err != nil {
		return nil, err
	}
	for _, opt := range opts {
		opt(raw)
	}
	rt, tp := raw.Seams()
	return &seamBackedProvider{Provider: runtime.NewProviderFromSeams(rt, tp), raw: raw}, nil
}

// ObserveLivenessWithError preserves Kubernetes probe uncertainty across the
// production seam wrapper. The generic seam adapter only has boolean
// IsRunning/ProcessAlive methods, which would turn a transient exec failure
// into a false zombie observation.
func (s *seamBackedProvider) ObserveLivenessWithError(name string, processNames []string) (runtime.Liveness, error) {
	return s.raw.ObserveLivenessWithError(name, processNames)
}

// Stop deletes the session's pods through the underlying provider: one pod
// list and the deletes, with no exec. The seam Stop's only other steps are
// the Open probes and Attachment.Close, a no-op for k8s (seams.go), and its
// Runtime.Teardown is this same Stop.
func (s *seamBackedProvider) Stop(name string) error {
	return s.raw.Stop(name)
}

// Interrupt sends Ctrl-C through the underlying provider, bounded by
// interruptTimeout. The seam Interrupt adds only the attach() liveness gate:
// two unbounded IsRunning execs in front of the bounded one. Without the gate,
// a missing pod or tmux session is still a best-effort nil.
func (s *seamBackedProvider) Interrupt(name string) error {
	return s.raw.Interrupt(name)
}

// IsRunning passes through to the underlying provider; the seam's
// Runtime.Open is this same probe.
func (s *seamBackedProvider) IsRunning(name string) bool {
	return s.raw.IsRunning(name)
}

// IsAttached passes through to the underlying provider's single probe; the
// seam path adds the attach() liveness gate and a full Attachment.Observe
// (activity, process and attachment execs) to read one field.
func (s *seamBackedProvider) IsAttached(name string) bool {
	return s.raw.IsAttached(name)
}

// IsAttachedWithError passes through to the underlying provider's
// error-bearing probe. Without it, runtime.IsAttachedWithError falls back to
// the bool IsAttached and drops a probe failure.
func (s *seamBackedProvider) IsAttachedWithError(name string) (bool, error) {
	return s.raw.IsAttachedWithError(name)
}

// GetLastActivity passes through to the underlying provider's activity read
// (poke discount included); the seam path adds the attach() liveness gate and
// a full Attachment.Observe, and drops the read's error.
func (s *seamBackedProvider) GetLastActivity(name string) (time.Time, error) {
	return s.raw.GetLastActivity(name)
}

// SleepCapability passes through to the underlying provider (non-seam).
func (s *seamBackedProvider) SleepCapability(name string) runtime.SessionSleepCapability {
	return s.raw.SleepCapability(name)
}

// Relaunch passes through to the underlying provider's warm-pod relaunch
// (respawn-pane via execInPod; B2, RelaunchProvider).
func (s *seamBackedProvider) Relaunch(ctx context.Context, name string, cfg runtime.Config) error {
	return s.raw.Relaunch(ctx, name, cfg)
}

// ListRunningComplete passes the underlying provider's listing attestation
// through; the seams route ListRunning to the same raw listing.
func (s *seamBackedProvider) ListRunningComplete() bool {
	return s.raw.ListRunningComplete()
}

// ListRunningShared passes the underlying provider's shared listing through.
func (s *seamBackedProvider) ListRunningShared() bool {
	return s.raw.ListRunningShared()
}

// OpenObservationScope passes through to the underlying provider's
// observation scope: the reads it serves (IsRunning, ObserveLivenessWithError,
// IsAttached(WithError), GetLastActivity, GetMeta) all reach the raw provider
// from here.
func (s *seamBackedProvider) OpenObservationScope() (closeScope func()) {
	return s.raw.OpenObservationScope()
}

// ForgetObservation passes through to the underlying provider.
func (s *seamBackedProvider) ForgetObservation(name string) {
	s.raw.ForgetObservation(name)
}

// Option configures a provider NewSeamBacked builds.
type Option func(*Provider)

// WithCityName names the controller's city: the name goes into each pod's
// remote-stage record.
func WithCityName(cityName string) Option {
	return func(p *Provider) { p.cityName = cityName }
}
