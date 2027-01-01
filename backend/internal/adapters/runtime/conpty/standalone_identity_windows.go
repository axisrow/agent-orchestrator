//go:build windows

package conpty

import (
	"strconv"

	"golang.org/x/sys/windows"
)

// Capture and recheck the actual host process creation time, not merely a PID.
// A reused PID is not ownership evidence; a missing query refuses input.
func standalonePIDStart(pid int) string {
	if pid <= 0 {
		return ""
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return ""
	}
	defer func() { _ = windows.CloseHandle(h) }()
	var creation, exit, kernel, user windows.Filetime
	if windows.GetProcessTimes(h, &creation, &exit, &kernel, &user) != nil {
		return ""
	}
	ticks := creation.Nanoseconds()
	if ticks == 0 {
		return ""
	}
	return strconv.FormatInt(ticks, 10)
}
