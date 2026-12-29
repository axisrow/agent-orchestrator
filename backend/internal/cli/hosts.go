package cli

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/hostcall"
)

// knownHost is one machine --host may name, in the shape a host directory lists it.
type knownHost struct {
	HostID string `json:"hostId"`
	Label  string `json:"label"`
	URL    string `json:"url"`
	Token  string `json:"token"`
}

func (h knownHost) name() string { return cmp.Or(h.Label, h.HostID) }

// hostReadCommands are the only commands that take --host. Each reads through
// GET and changes nothing; a changing command has no flag, so --host is a
// usage error there.
var hostReadCommands = map[string]bool{
	"ao session ls":      true,
	"ao session get":     true,
	"ao project ls":      true,
	"ao project get":     true,
	"ao orchestrator ls": true,
}

var (
	errNotDelivered = errors.New("nothing was sent")
	errHostReadOnly = errors.New("--host only reads: this call would change something, so run it on that machine")
)

// fileKnownHosts reads the host directory afresh on every call. A missing file
// means no machine is known; anything else wrong with it is an error, so a
// mistyped entry never silently loses its address or its token.
func fileKnownHosts(bool) ([]knownHost, error) {
	cfg, err := config.Load()
	if err != nil {
		return nil, err
	}
	path := filepath.Join(cfg.DataDir, "cli-hosts.json")
	data, err := os.ReadFile(path) // #nosec G304 -- fixed file under the AO data dir.
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var file struct {
		Hosts []knownHost `json:"hosts"`
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&file); err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("read %s: unexpected data after the host list", path)
	}
	seen, secret := map[string]bool{}, false
	for i, host := range file.Hosts {
		switch {
		case host.HostID == "" || strings.TrimSpace(host.HostID) != host.HostID:
			return nil, fmt.Errorf("%s: hosts[%d] needs a hostId without surrounding spaces", path, i)
		case seen[host.HostID]:
			return nil, fmt.Errorf("%s: hosts[%d] repeats hostId %q", path, i, host.HostID)
		case host.URL != "" && !addressAllowed(host.URL):
			return nil, fmt.Errorf("%s: hosts[%d] has an unusable url %q: http only on 127.0.0.1 or localhost, https elsewhere", path, i, host.URL)
		}
		seen[host.HostID], secret = true, secret || host.Token != ""
	}
	if secret && runtime.GOOS != "windows" {
		if info, err := os.Stat(path); err == nil && info.Mode().Perm()&0o077 != 0 {
			return nil, fmt.Errorf("%s holds tokens and lets other users read it; run chmod 600 on it", path)
		}
	}
	return file.Hosts, nil
}

// addressAllowed keeps plain HTTP on loopback, where an SSH tunnel reaches a
// daemon's listener; anywhere else the address must be https.
func addressAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return false
	}
	switch u.Scheme {
	case "https":
		return u.Host != ""
	case "http":
		ip := net.ParseIP(u.Hostname())
		return u.Host != "" && (u.Hostname() == "localhost" || ip != nil && ip.IsLoopback())
	}
	return false
}

func addHostFlag(cmd *cobra.Command, c *commandContext) {
	if hostReadCommands[cmd.CommandPath()] {
		cmd.Flags().StringVar(&c.host, "host", "", "Read from one machine, by `NAME` or ID from `ao hosts`")
	}
	for _, child := range cmd.Commands() {
		addHostFlag(child, c)
	}
}

type hostJSON struct {
	Name   string `json:"name"`
	HostID string `json:"hostId"`
	URL    string `json:"url"`
	Online bool   `json:"online"`
}

func newHostsCommand(c *commandContext) *cobra.Command {
	var jsonOut bool
	cmd := &cobra.Command{
		Use:   "hosts",
		Short: "List the machines a read command can run on with --host",
		Args:  noArgs,
		RunE:  func(cmd *cobra.Command, _ []string) error { return c.listHosts(cmd, jsonOut) },
	}
	cmd.Flags().BoolVar(&jsonOut, "json", false, "Output machines as JSON")
	return cmd
}

func (c *commandContext) listHosts(cmd *cobra.Command, jsonOut bool) error {
	hosts, err := c.deps.KnownHosts(true)
	if err != nil {
		return err
	}
	client := hostcall.NewClient(c.deps.HTTPClient, 2*time.Second)
	online := make([]bool, len(hosts))
	var wg sync.WaitGroup
	for i, host := range hosts {
		if host.URL == "" {
			continue
		}
		wg.Go(func() { online[i] = c.checkHostIdentity(cmd.Context(), client, host) == nil })
	}
	wg.Wait()
	rows := make([]hostJSON, len(hosts))
	for i, host := range hosts {
		rows[i] = hostJSON{Name: host.Label, HostID: host.HostID, URL: host.URL, Online: online[i]}
	}
	if jsonOut {
		return writeJSON(cmd.OutOrStdout(), map[string][]hostJSON{"hosts": rows})
	}
	out := cmd.OutOrStdout()
	if len(hosts) == 0 {
		_, err := fmt.Fprintln(out, "No machines are known to this ao.")
		return err
	}
	writer := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(writer, "NAME\tID\tSTATUS\tADDRESS"); err != nil {
		return err
	}
	for i, host := range hosts {
		status := "offline"
		if online[i] {
			status = "online"
		}
		if _, err := fmt.Fprintf(writer, "%s\t%s\t%s\t%s\n", host.Label, host.HostID, status, host.URL); err != nil {
			return err
		}
	}
	return writer.Flush()
}

// doJSONOnHost runs one read on --host's machine. Only GET reaches it.
func (c *commandContext) doJSONOnHost(ctx context.Context, method, path string, body, out any, headers map[string]string, timeout time.Duration) error {
	if method != http.MethodGet {
		return errHostReadOnly
	}
	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			return err
		}
	}
	resp, err := c.sendToHost(ctx, method, path, data, headers, timeout)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	return c.readResponse(resp, method, path, out)
}

// sendToHost calls --host's daemon at the address and token the directory
// lists for it. A refused token, another machine at the address, or an address
// that stopped answering is retried once if the directory now lists it differently.
func (c *commandContext) sendToHost(ctx context.Context, method, path string, body []byte, headers map[string]string, timeout time.Duration) (*http.Response, error) {
	host, err := c.pinHost(false)
	if err != nil {
		return nil, err
	}
	resp, err := c.callHost(ctx, host, method, path, body, headers, timeout)
	if err == nil && resp.StatusCode != http.StatusUnauthorized && resp.StatusCode != http.StatusMisdirectedRequest {
		return resp, nil
	}
	if err != nil && method != http.MethodGet && !errors.Is(err, errNotDelivered) {
		return nil, err
	}
	fresh, refreshErr := c.pinHost(true)
	if refreshErr != nil || (fresh.URL == host.URL && (err != nil || fresh.Token == host.Token)) {
		return resp, err
	}
	if resp != nil {
		_ = resp.Body.Close()
	}
	return c.callHost(ctx, fresh, method, path, body, headers, timeout)
}

func (c *commandContext) callHost(ctx context.Context, host knownHost, method, path string, body []byte, headers map[string]string, timeout time.Duration) (*http.Response, error) {
	base := strings.TrimRight(host.URL, "/")
	client := hostcall.NewClient(c.deps.HTTPClient, timeout)
	if err := c.checkHostIdentity(ctx, client, host); err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for name, value := range headers {
		req.Header.Set(name, value)
	}
	if host.Token != "" {
		req.Header.Set("Authorization", "Bearer "+host.Token)
	}
	req.Header.Set("X-AO-Expected-Host-ID", host.HostID)
	resp, err := client.Do(req) // #nosec G704 -- the address is one the directory lists for this machine.
	if err != nil {
		return nil, daemonUnavailableError{message: fmt.Sprintf("reach %s: %v", host.name(), err), cause: err}
	}
	if resp.StatusCode == 530 {
		_ = resp.Body.Close()
		return nil, daemonUnavailableError{message: host.name() + " is offline", cause: errNotDelivered}
	}
	return resp, nil
}

func (c *commandContext) checkHostIdentity(ctx context.Context, client *http.Client, host knownHost) error {
	err := hostcall.CheckIdentity(ctx, client, hostcall.Host(host))
	var unreachable *hostcall.UnreachableError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &unreachable) && unreachable.Offline:
		return daemonUnavailableError{message: host.name() + " is offline", cause: errNotDelivered}
	case unreachable != nil:
		return daemonUnavailableError{message: fmt.Sprintf("reach %s: %v", host.name(), unreachable.Err), cause: errors.Join(errNotDelivered, unreachable.Err)}
	case errors.Is(err, hostcall.ErrIncompatible):
		return fmt.Errorf("%s runs an AO version this ao cannot talk to; update both to the same release", host.name())
	}
	return fmt.Errorf("%s's address now reaches another machine; %w", host.name(), errNotDelivered)
}

func (c *commandContext) pinHost(refresh bool) (knownHost, error) {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	return c.resolveHost(refresh)
}

// resolveHost finds --host among the known machines by ID or name, reading
// the directory again when the list has no usable match.
func (c *commandContext) resolveHost(refresh bool) (knownHost, error) {
	hosts, err := c.deps.KnownHosts(refresh)
	if err != nil {
		return knownHost{}, err
	}
	var named []knownHost
	for _, host := range hosts {
		if host.HostID == cmp.Or(c.hostID, c.host) {
			named = []knownHost{host}
			break
		}
		if c.hostID == "" && strings.EqualFold(host.Label, c.host) {
			named = append(named, host)
		}
	}
	if len(named) > 1 {
		return knownHost{}, fmt.Errorf("%d machines are named %q; pass its ID from `ao hosts`", len(named), c.host)
	}
	if len(named) == 1 {
		match := named[0]
		if match.HostID == "" {
			return knownHost{}, fmt.Errorf("%s has no host ID", match.name())
		}
		// A unique label can still refer to an ID with conflicting entries.
		seen := false
		for _, host := range hosts {
			if host.HostID == match.HostID {
				if seen {
					return knownHost{}, fmt.Errorf("duplicate host ID %q in the directory", match.HostID)
				}
				seen = true
			}
		}
		// Keep the identity even if the address is missing and the label moves.
		c.hostID = match.HostID
		if match.URL != "" {
			return match, nil
		}
		if refresh {
			return knownHost{}, fmt.Errorf("%s has no address yet; run `ao remote-host status` on it", match.name())
		}
	}
	if !refresh {
		return c.resolveHost(true)
	}
	return knownHost{}, fmt.Errorf("no machine named %q; list them with `ao hosts`", c.host)
}
