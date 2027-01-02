# ao service status

Run `ao service status [--json]` on macOS or Linux to inspect the local user
service without starting or changing it. Use the same `AO_DATA_DIR` and
`AO_RUN_FILE` as the target instance. Custom paths select a suffixed service name.

- `installed` means the definition carries the AO service marker.
- `loaded` reports a loaded launchd job or active systemd unit. If systemd
  resolves the name to another file, check `conflictingUnit` instead.
- `daemon` reports [ao status](status.md) independently. A ready daemon can
  be running under the desktop app without an installed user service.
- On Linux, check `enabled` for persistent enablement and `linger` (when
  available) for whether user services can run while logged out.

This command does not install a service or verify startup after reboot.
