package settings

import "time"

func NewRegistryWithClock(store Store, clock func() time.Time) *Registry {
	registry := New(store, nil)
	registry.now = clock
	return registry
}

// SetFilesystemCreateAttemptHook observes filesystem create attempts in tests.
// It runs immediately before a semantics probe tries to create its directory.
func SetFilesystemCreateAttemptHook(fn func(string)) func() {
	filesystemCreateAttemptHook.Lock()
	previous := filesystemCreateAttemptHook.fn
	filesystemCreateAttemptHook.fn = fn
	filesystemCreateAttemptHook.Unlock()
	return func() {
		filesystemCreateAttemptHook.Lock()
		filesystemCreateAttemptHook.fn = previous
		filesystemCreateAttemptHook.Unlock()
	}
}

// SetProbeDirectoryRegistrationHook installs a test seam called after a probe
// has registered for its directory guard and before it attempts to acquire it.
func SetProbeDirectoryRegistrationHook(fn func(string)) func() {
	probeDirectoryRegistrationHook.Lock()
	previous := probeDirectoryRegistrationHook.fn
	probeDirectoryRegistrationHook.fn = fn
	probeDirectoryRegistrationHook.Unlock()
	return func() {
		probeDirectoryRegistrationHook.Lock()
		probeDirectoryRegistrationHook.fn = previous
		probeDirectoryRegistrationHook.Unlock()
	}
}

// SetProbeFilesystemSemanticsHook installs a synchronization hook for tests that
// need to observe an in-progress semantics probe. The returned function restores
// the previous hook. Production callers should not use this test seam.
func SetProbeFilesystemSemanticsHook(fn func()) func() {
	probeFilesystemSemanticsHook.Lock()
	previous := probeFilesystemSemanticsHook.fn
	probeFilesystemSemanticsHook.fn = fn
	probeFilesystemSemanticsHook.Unlock()
	return func() {
		probeFilesystemSemanticsHook.Lock()
		probeFilesystemSemanticsHook.fn = previous
		probeFilesystemSemanticsHook.Unlock()
	}
}

// WithProbeDirectory serializes filesystem probes for the normalized directory.
// Callers should use the complete probe helpers below rather than nesting this
// guard around them.
func WithProbeDirectory(path string, fn func(string) error) error {
	return withProbeDirectory(path, false, fn)
}
