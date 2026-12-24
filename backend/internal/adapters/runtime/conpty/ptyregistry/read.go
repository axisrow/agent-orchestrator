package ptyregistry

import "context"

// Read returns the registry exactly as stored. Unlike Scan it neither probes
// nor prunes: a caller that must not change AO state, such as a read-only
// audit, reads through this so a dead entry is reported instead of being
// rewritten away under the daemon. complete and err mean what they mean for
// Scan.
func Read(ctx context.Context) (entries []Entry, complete bool, err error) {
	registryMu.Lock()
	defer registryMu.Unlock()
	return readRaw(ctx)
}
