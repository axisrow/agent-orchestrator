package cli

import "testing"

func TestRemoteSnapshotOSFamily(t *testing.T) {
	for _, tc := range []struct {
		os, want string
	}{
		{"linux", "unix"}, {"darwin", "unix"}, {"freebsd", "unix"}, {"openbsd", "unix"},
		{"netbsd", "unix"}, {"dragonfly", "unix"}, {"solaris", "unix"}, {"illumos", "unix"}, {"aix", "unix"},
		{"windows", "windows"}, {"plan9", ""}, {"js", ""}, {"", ""}, {"PRIVATE", ""},
	} {
		t.Run(tc.os, func(t *testing.T) {
			if got := remoteSnapshotOSFamily(tc.os); got != tc.want {
				t.Fatalf("family = %q, want %q", got, tc.want)
			}
		})
	}
}
