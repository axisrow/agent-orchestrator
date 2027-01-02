package cli

// remoteSnapshotOSFamily returns only the coarse family used by the existing
// SSH pilot wrappers. Unsupported targets omit the optional snapshot field.
func remoteSnapshotOSFamily(goos string) string {
	switch goos {
	case "linux", "darwin", "freebsd", "openbsd", "netbsd", "dragonfly", "solaris", "illumos", "aix":
		return "unix"
	case "windows":
		return "windows"
	default:
		return ""
	}
}
