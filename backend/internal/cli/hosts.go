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
	"strings"
	"sync"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/hostcall"
)

// knownHost is one machine --host may name: its ID, its name and the local
// end of a tunnel to it. It carries no credential.
type knownHost struct {
	HostID string `json:"hostId"`
	Label  string `json:"label"`
	URL    string `json:"url"`
}

func (h knownHost) name() string { return cmp.Or(h.Label, h.HostID) }

func (h knownHost) remote() hostcall.Host {
	return hostcall.Host{HostID: h.HostID, Label: h.Label, URL: h.URL}
}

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

// fileKnownHosts reads the host list afresh on every call. A missing file
// means no machine is known; anything else wrong with it is an error, so a
// mistyped entry never silently loses its address.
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
		return nil, fmt.Errorf("read %s: not a valid host list: %s", path, listProblem(err))
	}
	if err := dec.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("read %s: unexpected data after the host list", path)
	}
	seen := map[string]bool{}
	for i, host := range file.Hosts {
		switch {
		case host.HostID == "" || strings.TrimSpace(host.HostID) != host.HostID:
			return nil, fmt.Errorf("%s: hosts[%d] needs a hostId without surrounding spaces", path, i)
		case seen[host.HostID]:
			return nil, fmt.Errorf("%s: hosts[%d] repeats an earlier hostId", path, i)
		case host.URL != "" && !addressAllowed(host.URL):
			return nil, fmt.Errorf("%s: hosts[%d] needs an http address on 127.0.0.1 or localhost, the local end of a tunnel you already run", path, i)
		}
		seen[host.HostID] = true
	}
	return file.Hosts, nil
}

// listProblem names what is wrong with a host list without echoing its text.
func listProblem(err error) string {
	var syntax *json.SyntaxError
	var wrongType *json.UnmarshalTypeError
	switch {
	case errors.As(err, &wrongType):
		return "a field has the wrong type"
	case errors.As(err, &syntax):
		return "malformed JSON"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "empty or truncated"
	case strings.Contains(err.Error(), "unknown field"):
		return "an unknown field; an entry holds a hostId, a label and an address, nothing else"
	}
	return "it does not parse"
}

// addressAllowed accepts plain HTTP on loopback only: the local end of a
// tunnel the user already runs to that machine's daemon.
func addressAllowed(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return u.Scheme == "http" && u.Host != "" && (u.Hostname() == "localhost" || ip != nil && ip.IsLoopback())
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
	states := make([]string, len(hosts))
	var wg sync.WaitGroup
	for i, host := range hosts {
		if host.URL == "" {
			continue
		}
		wg.Go(func() {
			err := hostcall.CheckIdentity(cmd.Context(), client, host.remote())
			switch {
			case err == nil:
				states[i] = "online"
			case errors.Is(err, hostcall.ErrIncompatible):
				states[i] = "incompatible"
			case errors.Is(err, hostcall.ErrOtherMachine):
				states[i] = "other machine"
			default:
				states[i] = "offline"
			}
		})
	}
	wg.Wait()
	rows := make([]hostJSON, len(hosts))
	for i, host := range hosts {
		rows[i] = hostJSON{Name: host.Label, HostID: host.HostID, URL: host.URL, Online: states[i] == "online"}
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
		status := cmp.Or(states[i], "offline")
		if host.URL == "" {
			status = "no address"
		}
		if _, err := fmt.Fprintf(writer, "%s\t%s\t%s\t%s\n", host.name(), host.HostID, status, host.URL); err != nil {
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

// sendToHost calls --host's machine at the address the host list gives it. A
// refused read, another machine at the address, or an address that stopped
// answering is retried once if the list now gives a different address.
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
	if refreshErr != nil || fresh.URL == host.URL {
		return resp, err
	}
	if resp != nil {
		_ = resp.Body.Close()
	}
	return c.callHost(ctx, fresh, method, path, body, headers, timeout)
}

// callHost checks the machine's identity, then sends one request that names
// it. No credential is sent: the address is a loopback tunnel the user runs.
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
	req.Header.Set("X-AO-Expected-Host-ID", host.HostID)
	resp, err := client.Do(req) // #nosec G704 -- the address is a loopback tunnel the user runs to this machine.
	if err != nil {
		return nil, daemonUnavailableError{message: "cannot reach that machine: the address did not answer the read", cause: err}
	}
	if resp.StatusCode == 530 {
		_ = resp.Body.Close()
		return nil, daemonUnavailableError{message: "that machine is offline", cause: errNotDelivered}
	}
	return resp, nil
}

func (c *commandContext) checkHostIdentity(ctx context.Context, client *http.Client, host knownHost) error {
	err := hostcall.CheckIdentity(ctx, client, host.remote())
	var unreachable *hostcall.UnreachableError
	switch {
	case err == nil:
		return nil
	case errors.As(err, &unreachable) && unreachable.Offline:
		return daemonUnavailableError{message: "that machine is offline; nothing was sent", cause: errNotDelivered}
	case unreachable != nil:
		return daemonUnavailableError{message: "cannot reach that machine: the address did not answer; nothing was sent", cause: errors.Join(errNotDelivered, unreachable.Err)}
	case errors.Is(err, hostcall.ErrIncompatible):
		return fmt.Errorf("that machine runs an AO version this ao cannot talk to; update both to the same release")
	}
	return fmt.Errorf("that machine's address now reaches another machine; %w", errNotDelivered)
}

func (c *commandContext) pinHost(refresh bool) (knownHost, error) {
	c.hostMu.Lock()
	defer c.hostMu.Unlock()
	return c.resolveHost(refresh)
}

// resolveHost finds --host among the known machines by ID or name, reading
// the host list again when it has no usable match.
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
		return knownHost{}, fmt.Errorf("%d machines share that name; pass its ID from `ao hosts`", len(named))
	}
	if len(named) == 1 {
		match := named[0]
		if match.HostID == "" {
			return knownHost{}, errors.New("that machine has no host ID; fix its entry in the host list")
		}
		// A unique label can still refer to an ID with conflicting entries.
		seen := false
		for _, host := range hosts {
			if host.HostID == match.HostID {
				if seen {
					return knownHost{}, errors.New("that machine's hostId is listed twice; fix the host list")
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
			return knownHost{}, errors.New("that machine has no address yet; run `ao remote-host status` on it")
		}
	}
	if !refresh {
		return c.resolveHost(true)
	}
	return knownHost{}, errors.New("no machine has that name or ID; list them with `ao hosts`")
}
