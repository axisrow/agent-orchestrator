package ports

import "context"

// StartedShellInputRuntime is an opt-in capability only for an already-started
// ordinary shell created with a runtime-recorded lifetime. Attach must bind the
// exact captured runtime, never start a deferred shell or re-resolve another
// handle; the returned stream is invalidated on disconnect.
type StartedShellInputRuntime interface {
	StartedShellInputAlive(context.Context, FencedRuntimeRef) bool
	AttachStartedShellInput(context.Context, FencedRuntimeRef) (Stream, error)
}
