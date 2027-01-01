package ports

import "context"

// NativeContextExclusiveCreator creates a replacement only in the same absent
// runtime namespace. Existing/concurrently created targets must be left intact.
// A name-based restart, destroy, fallback or attach is not allowed. An uncertain
// create returns an error without destructive cleanup; callers still require
// positive ownership of the new generation before recording success.
type NativeContextExclusiveCreator interface {
	CreateNativeContextIfAbsent(context.Context, FencedRuntimeRef, RuntimeConfig) (RuntimeHandle, error)
}
