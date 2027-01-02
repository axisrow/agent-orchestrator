package cli

// macOS user service lifecycle adapted from upstream service.go at 49925f42.
// Keep the existing read-only Linux status command. No system service, sudo,
// desktop activation, workspace cleanup or other platform mutation is added.

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/aoagents/agent-orchestrator/backend/internal/config"
	"github.com/aoagents/agent-orchestrator/backend/internal/datadirlock"
	"github.com/aoagents/agent-orchestrator/backend/internal/runfile"
)

const macServiceGoneWait = 30 * time.Second

type macServiceOptions struct {
	port         int
	noWait, json bool
	timeout      time.Duration
}

type macServiceSpec struct {
	status serviceStatus
	args   []string
	env    map[string]string
	port   int
}

func newMacServiceCommand(c *commandContext, install bool) *cobra.Command {
	opts := macServiceOptions{timeout: defaultServeReadyTimeout}
	use, short := "uninstall", "Stop and remove the owned macOS user service"
	if install {
		use, short = "install", "Install and start a macOS user service that runs ao serve"
	}
	cmd := &cobra.Command{
		Use: use, Short: short, Args: noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if runtime.GOOS != "darwin" {
				return errors.New("ao service install/uninstall currently supports macOS only; service status remains read-only on Linux")
			}
			if opts.timeout <= 0 || opts.port < 0 || opts.port > 65535 || (opts.port == 0 && cmd.Flags().Changed("port")) {
				return usageError{errors.New("invalid service port or timeout")}
			}
			var st serviceStatus
			var err error
			if install {
				st, err = c.installMacService(cmd.Context(), opts)
			} else {
				st, err = c.uninstallMacService(cmd.Context(), opts)
			}
			if err != nil {
				return err
			}
			if opts.json {
				return writeJSON(cmd.OutOrStdout(), st)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Orchestrator service (%s %s)\n  file: %s\n  installed: %t\n  loaded: %t\n", st.Manager, st.Name, st.File, st.Installed, st.Loaded)
			if err != nil {
				return err
			}
			return writeStatus(cmd, st.Daemon)
		},
	}
	cmd.Flags().BoolVar(&opts.json, "json", false, "Output service status as JSON")
	cmd.Flags().DurationVar(&opts.timeout, "timeout", defaultServeReadyTimeout, "Bound service readiness or removal wait")
	if install {
		cmd.Flags().IntVar(&opts.port, "port", 0, "Loopback port (default: AO_PORT, else 3001)")
		cmd.Flags().BoolVar(&opts.noWait, "no-wait", false, "Return after the service is loaded, without waiting for daemon readiness")
	}
	return cmd
}

func (c *commandContext) macServiceSpec(port int) (macServiceSpec, error) {
	cfg, err := config.Load()
	if err != nil {
		return macServiceSpec{}, err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return macServiceSpec{}, err
	}
	exe, err := c.deps.Executable()
	if err != nil {
		return macServiceSpec{}, err
	}
	if exe, err = filepath.Abs(exe); err != nil {
		return macServiceSpec{}, err
	}
	// Preserve the existing status-only canonical suffix calculation.
	data, run := canonicalPath(cfg.DataDir), canonicalPath(cfg.RunFilePath)
	st := serviceStatus{Manager: "launchd", Daemon: daemonStatus{DataDir: data, RunFile: run}}
	st.Name = "dev.agent-orchestrator.serve" + serviceSuffix(home, st.Daemon)
	st.File = filepath.Join(home, "Library", "LaunchAgents", st.Name+".plist")
	if port == 0 {
		port = cfg.Port
	}
	// Store canonical state paths explicitly because launchd does not inherit
	// the installing shell's working directory. Never carry arbitrary secrets.
	env := map[string]string{"HOME": home, "AO_DATA_DIR": data, "AO_RUN_FILE": run, "AO_PORT": strconv.Itoa(port)}
	for _, k := range []string{"PATH", "DO_NOT_TRACK"} {
		if v := os.Getenv(k); v != "" {
			env[k] = v
		}
	}
	return macServiceSpec{status: st, args: []string{exe, "serve", "--foreground", "--port", strconv.Itoa(port)}, env: env, port: port}, nil
}

// Adapted from upstream renderLaunchdPlist: only a failure restarts a cleanly
// stopped daemon; the session processes must survive service termination.
func renderMacServicePlist(spec macServiceSpec) []byte {
	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	b.WriteString("<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n")
	b.WriteString("<!-- " + serviceMarker + " -->\n<plist version=\"1.0\">\n<dict>\n")
	escape := func(value string) string {
		var buf bytes.Buffer
		_ = xml.EscapeText(&buf, []byte(value))
		return buf.String()
	}
	fmt.Fprintf(&b, "\t<key>Label</key>\n\t<string>%s</string>\n\t<key>ProgramArguments</key>\n\t<array>\n", escape(spec.status.Name))
	for _, a := range spec.args {
		fmt.Fprintf(&b, "\t\t<string>%s</string>\n", escape(a))
	}
	b.WriteString("\t</array>\n\t<key>EnvironmentVariables</key>\n\t<dict>\n")
	keys := make([]string, 0, len(spec.env))
	for k := range spec.env {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		fmt.Fprintf(&b, "\t\t<key>%s</key>\n\t\t<string>%s</string>\n", escape(k), escape(spec.env[k]))
	}
	b.WriteString("\t</dict>\n\t<key>RunAtLoad</key>\n\t<true/>\n\t<key>KeepAlive</key>\n\t<dict>\n\t\t<key>SuccessfulExit</key>\n\t\t<false/>\n\t</dict>\n\t<key>ThrottleInterval</key>\n\t<integer>10</integer>\n\t<key>AbandonProcessGroup</key>\n\t<true/>\n</dict>\n</plist>\n")
	return []byte(b.String())
}

// A marker in arbitrary content is not enough. Accept only the expected
// launchd Label and an absolute ao serve --foreground command in a regular
// non-symlink plist. Reinstall never overwrites a different definition.
type servicePlistNode struct {
	XMLName  xml.Name
	Text     string
	Children []servicePlistNode
}

// The definition is user-owned but may have been replaced by unrelated data.
// Parse only the bounded plist vocabulary we write, with no custom entity
// table or directive processing. Do not deserialize arbitrary recursive XML.
func parseServicePlist(content []byte) (servicePlistNode, error) {
	if len(content) > 1<<20 {
		return servicePlistNode{}, errors.New("service definition too large")
	}
	dec := xml.NewDecoder(bytes.NewReader(content))
	dec.Strict = true
	var stack []servicePlistNode
	var root servicePlistNode
	seenRoot, seenDecl, seenDoctype := false, false, false
	for count := 0; count < 512; count++ {
		tok, err := dec.Token()
		if errors.Is(err, io.EOF) {
			if seenRoot && len(stack) == 0 {
				return root, nil
			}
			return servicePlistNode{}, errors.New("incomplete service definition")
		}
		if err != nil {
			return servicePlistNode{}, err
		}
		switch v := tok.(type) {
		case xml.ProcInst:
			if v.Target != "xml" || seenDecl || seenDoctype || seenRoot {
				return servicePlistNode{}, errors.New("unsupported XML processing instruction")
			}
			seenDecl = true
		case xml.Directive:
			if seenRoot || seenDoctype || string(v) != `DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd"` {
				return servicePlistNode{}, errors.New("unsupported XML directive")
			}
			// This is a fixed literal declaration, not a DTD to load or expand.
			seenDoctype = true
		case xml.Comment:
			// Ownership is separately established by exact generated bytes.
		case xml.StartElement:
			if v.Name.Space != "" || len(stack) >= 8 {
				return servicePlistNode{}, errors.New("invalid plist depth or namespace")
			}
			if len(stack) == 0 {
				if seenRoot || v.Name.Local != "plist" || len(v.Attr) != 1 || v.Attr[0].Name.Space != "" || v.Attr[0].Name.Local != "version" || v.Attr[0].Value != "1.0" {
					return servicePlistNode{}, errors.New("invalid plist root")
				}
				seenRoot = true
			} else {
				if len(v.Attr) != 0 {
					return servicePlistNode{}, errors.New("unsupported plist attributes")
				}
				switch v.Name.Local {
				case "dict", "array", "key", "string", "integer", "true", "false":
				default:
					return servicePlistNode{}, errors.New("unsupported plist element")
				}
			}
			stack = append(stack, servicePlistNode{XMLName: v.Name})
		case xml.CharData:
			if len(stack) == 0 {
				if strings.TrimSpace(string(v)) != "" {
					return servicePlistNode{}, errors.New("text outside plist root")
				}
				continue
			}
			n := &stack[len(stack)-1]
			n.Text += string(v)
		case xml.EndElement:
			if len(stack) == 0 || stack[len(stack)-1].XMLName != v.Name {
				return servicePlistNode{}, errors.New("invalid plist nesting")
			}
			n := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if len(stack) == 0 {
				root = n
			} else {
				parent := &stack[len(stack)-1]
				parent.Children = append(parent.Children, n)
			}
		default:
			return servicePlistNode{}, errors.New("unsupported XML token")
		}
	}
	return servicePlistNode{}, errors.New("service definition token limit exceeded")
}

func ownedMacServicePlist(content []byte, label string) bool {
	if !bytes.Contains(content, []byte("<!-- "+serviceMarker+" -->")) {
		return false
	}
	doc, err := parseServicePlist(content)
	if err != nil || doc.XMLName.Local != "plist" || len(doc.Children) != 1 || doc.Children[0].XMLName.Local != "dict" {
		return false
	}
	items := doc.Children[0].Children
	if len(items)%2 != 0 {
		return false
	}
	seen := map[string]bool{}
	labelOK, argsOK := false, false
	for i := 0; i < len(items); i += 2 {
		key, value := items[i], items[i+1]
		if key.XMLName.Local != "key" || seen[key.Text] {
			return false
		}
		seen[key.Text] = true
		switch key.Text {
		case "Label":
			labelOK = value.XMLName.Local == "string" && value.Text == label
		case "ProgramArguments":
			a := value.Children
			argsOK = value.XMLName.Local == "array" && len(a) >= 3 && a[0].XMLName.Local == "string" && filepath.IsAbs(a[0].Text) && a[1].XMLName.Local == "string" && a[1].Text == "serve" && a[2].XMLName.Local == "string" && a[2].Text == "--foreground"
		}
	}
	return labelOK && argsOK
}

func readMacServiceFile(spec macServiceSpec) ([]byte, bool, error) {
	info, err := os.Lstat(spec.status.File)
	if errors.Is(err, os.ErrNotExist) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil, false, errors.New("service definition is not a regular owned plist; leaving it alone")
	}
	file, err := os.Open(spec.status.File)
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = file.Close() }()
	openInfo, err := file.Stat()
	if err != nil || !os.SameFile(info, openInfo) {
		return nil, false, errors.New("service definition changed during read")
	}
	data, err := io.ReadAll(io.LimitReader(file, (1<<20)+1))
	if err != nil {
		return nil, false, err
	}
	final, err := os.Lstat(spec.status.File)
	if err != nil || !final.Mode().IsRegular() || !os.SameFile(info, final) || len(data) > 1<<20 {
		return nil, false, errors.New("service definition changed during read")
	}
	if !ownedMacServicePlist(data, spec.status.Name) {
		return nil, false, errors.New("service definition was not written by ao service install; leaving it alone")
	}
	return data, true, nil
}

type macServiceJob struct {
	loaded   bool
	pid      int
	inactive bool
	identity bool
}

func (c *commandContext) inspectMacServiceJob(ctx context.Context, spec macServiceSpec) (macServiceJob, error) {
	out, err := c.deps.CommandOutput(ctx, "launchctl", "print", macServiceTarget(spec))
	if err != nil {
		// Reuse existing status semantics: not-found is distinct from a
		// manager error. A failed query must never authorize a file mutation.
		var exitErr *exec.ExitError
		if (errors.As(err, &exitErr) && exitErr.ExitCode() == 113) || strings.Contains(err.Error(), "exit status 113") || strings.Contains(string(out), "Could not find service") {
			return macServiceJob{}, nil
		}
		return macServiceJob{}, fmt.Errorf("query launchd definition: %w", err)
	}
	job := macServiceJob{loaded: true}
	var printedPath, printedState string
	stateCount := 0
	job.identity = matchesMacServiceRuntime(out, spec)
	for _, line := range strings.Split(string(out), "\n") {
		line = strings.TrimSpace(line)
		if raw, ok := strings.CutPrefix(line, "path = "); ok {
			if printedPath != "" || !filepath.IsAbs(raw) {
				return macServiceJob{}, errors.New("ambiguous launchd definition path")
			}
			printedPath = raw
		}
		if raw, ok := strings.CutPrefix(line, "state = "); ok {
			stateCount++
			printedState = raw
		}
		if raw, ok := strings.CutPrefix(line, "pid = "); ok {
			pid, err := strconv.Atoi(raw)
			if err != nil || pid <= 1 || job.pid != 0 {
				return macServiceJob{}, errors.New("ambiguous launchd service PID")
			}
			job.pid = pid
		}
	}
	if printedPath == "" || canonicalPath(printedPath) != canonicalPath(spec.status.File) {
		return macServiceJob{}, errors.New("launchd label belongs to another or unverified definition; leaving it alone")
	}
	job.inactive = job.pid == 0 && stateCount == 1 && printedState == "not running"
	return job, nil
}

// Compare the executable, complete arguments and explicit environment of the
// *loaded* launchd job, not just its potentially replaced plist path. Unknown
// or ambiguous print formats cannot authorize a mutating operation.
func matchesMacServiceRuntime(out []byte, spec macServiceSpec) bool {
	var program string
	var args []string
	env := map[string]string{}
	programCount, argsCount, envCount := 0, 0, 0
	section := ""
	for _, raw := range strings.Split(string(out), "\n") {
		line := strings.TrimSpace(raw)
		if section != "" {
			if line == "}" {
				section = ""
				continue
			}
			if line == "" {
				continue
			}
			if strings.Contains(line, "{") {
				return false
			}
			if section == "args" {
				args = append(args, line)
				continue
			}
			k, v, ok := strings.Cut(line, " => ")
			if !ok || k == "" {
				return false
			}
			if _, seen := env[k]; seen {
				return false
			}
			env[k] = v
			continue
		}
		if v, ok := strings.CutPrefix(line, "program = "); ok {
			programCount++
			program = v
		}
		if line == "arguments = {" {
			argsCount++
			section = "args"
		}
		if line == "environment = {" {
			envCount++
			section = "env"
		}
	}
	if section != "" || programCount != 1 || argsCount != 1 || envCount != 1 || len(spec.args) == 0 || program != spec.args[0] || !slices.Equal(args, spec.args) {
		return false
	}
	// launchd may inject its service-name marker; it is not user configuration.
	if v, ok := env["XPC_SERVICE_NAME"]; ok {
		if v != spec.status.Name {
			return false
		}
		delete(env, "XPC_SERVICE_NAME")
	}
	if len(env) != len(spec.env) {
		return false
	}
	for k, v := range spec.env {
		if got, ok := env[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// On explicit uninstall, recover the original exact generated specification,
// not the invoking shell's changed PATH, executable or --port default.
func installedMacServiceSpec(spec macServiceSpec, content []byte) (macServiceSpec, error) {
	home := spec.env["HOME"]
	doc, err := parseServicePlist(content)
	if err != nil || !ownedMacServicePlist(content, spec.status.Name) {
		return spec, errors.New("unverified installed definition")
	}
	for i := 0; i < len(doc.Children[0].Children); i += 2 {
		key, value := doc.Children[0].Children[i], doc.Children[0].Children[i+1]
		switch key.Text {
		case "ProgramArguments":
			spec.args = nil
			for _, a := range value.Children {
				if a.XMLName.Local != "string" {
					return spec, errors.New("unverified installed arguments")
				}
				spec.args = append(spec.args, a.Text)
			}
		case "EnvironmentVariables":
			spec.env = map[string]string{}
			if value.XMLName.Local != "dict" || len(value.Children)%2 != 0 {
				return spec, errors.New("unverified installed environment")
			}
			for j := 0; j < len(value.Children); j += 2 {
				k, v := value.Children[j], value.Children[j+1]
				if k.XMLName.Local != "key" || v.XMLName.Local != "string" {
					return spec, errors.New("unverified installed environment")
				}
				switch k.Text {
				case "HOME", "AO_DATA_DIR", "AO_RUN_FILE", "AO_PORT", "PATH", "DO_NOT_TRACK":
				default:
					return spec, errors.New("unverified installed environment")
				}
				if _, ok := spec.env[k.Text]; ok {
					return spec, errors.New("duplicate installed environment")
				}
				spec.env[k.Text] = v.Text
			}
		}
	}
	if len(spec.args) != 5 || spec.args[3] != "--port" || spec.env["HOME"] != home || spec.env["AO_PORT"] != spec.args[4] || spec.env["AO_DATA_DIR"] != spec.status.Daemon.DataDir || spec.env["AO_RUN_FILE"] != spec.status.Daemon.RunFile {
		return spec, errors.New("installed service identity differs")
	}
	port, err := strconv.Atoi(spec.args[4])
	if err != nil || port <= 0 || port > 65535 {
		return spec, errors.New("invalid installed port")
	}
	spec.port = port
	if !bytes.Equal(renderMacServicePlist(spec), content) {
		return spec, errors.New("installed definition differs from generated format")
	}
	return spec, nil
}

func (c *commandContext) stopExactMacServiceDaemon(ctx context.Context, expected daemonStatus, spec macServiceSpec) error {
	fresh, err := c.inspectDaemon(ctx)
	if err != nil {
		return err
	}
	if err := c.validateMacServiceDaemon(fresh, spec); err != nil {
		return err
	}
	if !fresh.owned || !sameWatchedBirth(expected, fresh) || fresh.Port != expected.Port || canonicalPath(fresh.RunFile) != canonicalPath(expected.RunFile) || canonicalPath(fresh.DataDir) != canonicalPath(expected.DataDir) {
		return errors.New("daemon identity changed before guarded shutdown; leaving it alone")
	}
	// Check the exact runfile birth again after the network probes, before POST.
	info, err := runfile.Read(fresh.RunFile)
	if err != nil {
		return err
	}
	if info == nil || info.PID != fresh.PID || info.Port != fresh.Port || !info.StartedAt.Equal(*fresh.StartedAt) {
		return errors.New("daemon runfile changed before guarded shutdown; leaving it alone")
	}
	return c.requestShutdown(ctx, fresh.Port)
}

func macServiceDomain() string                    { return fmt.Sprintf("gui/%d", os.Getuid()) }
func macServiceTarget(spec macServiceSpec) string { return macServiceDomain() + "/" + spec.status.Name }

// Reuse the existing OS advisory lock, but in a separate service-control
// directory; never acquire the daemon's own data-dir lock while waiting for it.
func servicePathUnderHome(home, path string) bool {
	rel, err := filepath.Rel(canonicalPath(home), canonicalPath(path))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func lockMacService(ctx context.Context, spec macServiceSpec) (func(), error) {
	dir := filepath.Join(spec.env["HOME"], ".ao", "service-control", spec.status.Name)
	if !servicePathUnderHome(spec.env["HOME"], dir) || !servicePathUnderHome(spec.env["HOME"], filepath.Dir(spec.status.File)) {
		return nil, errors.New("service path resolves outside the user home; leaving it alone")
	}
	lock, err := datadirlock.Acquire(ctx, dir, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("lock service changes: %w", err)
	}
	return func() { _ = lock.Release() }, nil
}

// Create-only atomic publication: a concurrent foreign file cannot be
// overwritten. A changed existing configuration requires explicit uninstall.
func createMacServiceFile(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".ao-service-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err = tmp.Write(content); err != nil {
		_ = tmp.Close()
		return err
	}
	if err = tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Link(name, path)
}
func removeExactMacServiceFile(spec macServiceSpec, expected []byte) error {
	data, exists, err := readMacServiceFile(spec)
	if err != nil {
		return err
	}
	if !exists {
		return nil
	}
	if !bytes.Equal(data, expected) {
		return errors.New("service definition changed; leaving it alone")
	}
	return os.Remove(spec.status.File)
}

func (c *commandContext) validateMacServiceDaemon(st daemonStatus, spec macServiceSpec) error {
	if st.State == stateStopped || (st.State == stateStale && !c.deps.ProcessAlive(st.PID)) {
		return nil
	}
	if st.State != stateReady && st.State != stateNotReady {
		return errors.New("existing daemon is unverified or unhealthy; leaving it alone")
	}
	if !st.owned || c.checkServeDataDir(st, spec.status.Daemon.DataDir) != nil || st.Port != spec.port {
		return errors.New("existing daemon does not match service data directory and port")
	}
	return nil
}

func (c *commandContext) installMacService(ctx context.Context, opts macServiceOptions) (serviceStatus, error) {
	spec, err := c.macServiceSpec(opts.port)
	if err != nil {
		return serviceStatus{}, err
	}
	unlock, err := lockMacService(ctx, spec)
	if err != nil {
		return serviceStatus{}, err
	}
	defer unlock()
	// Do not compete with the self-hosted installer for a service profile.
	for _, p := range []string{filepath.Join(spec.env["HOME"], "Library", "LaunchAgents", "dev.aoagents.self-hosted.plist")} {
		if _, err := os.Lstat(p); err == nil {
			return serviceStatus{}, errors.New("self-hosted service definition exists; leaving both alone")
		} else if !errors.Is(err, os.ErrNotExist) {
			return serviceStatus{}, err
		}
	}
	old, exists, err := readMacServiceFile(spec)
	if err != nil {
		return serviceStatus{}, err
	}
	content := renderMacServicePlist(spec)
	if exists && !bytes.Equal(old, content) {
		return serviceStatus{}, errors.New("owned service configuration differs; uninstall it explicitly before changing it")
	}
	job, err := c.inspectMacServiceJob(ctx, spec)
	if err != nil {
		return serviceStatus{}, err
	}
	if job.loaded && !exists {
		return serviceStatus{}, errors.New("launchd service is loaded without our definition; leaving it alone")
	}
	if job.loaded && !job.identity {
		return serviceStatus{}, errors.New("loaded service command or environment differs; leaving it alone")
	}
	before, err := c.inspectDaemon(ctx)
	if err != nil {
		return serviceStatus{}, err
	}
	if err := c.validateMacServiceDaemon(before, spec); err != nil {
		return serviceStatus{}, err
	}
	created := false
	if !exists {
		if err := createMacServiceFile(spec.status.File, content); err != nil {
			return serviceStatus{}, err
		}
		created = true
	}
	var bootAt time.Time
	if !job.loaded {
		bootAt = c.deps.Now()
		if _, err = c.deps.CommandOutput(ctx, "launchctl", "bootstrap", macServiceDomain(), spec.status.File); err != nil {
			// A failed client can have loaded the job. Reconcile read-only
			// under a bounded cancellation-independent context; never bootout
			// or erase evidence if load is uncertain.
			rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), macServiceGoneWait)
			defer cancel()
			current, readErr := c.inspectMacServiceJob(rctx, spec)
			if created && readErr == nil && !current.loaded {
				if cleanupErr := removeExactMacServiceFile(spec, content); cleanupErr != nil {
					return serviceStatus{}, fmt.Errorf("bootstrap failed; rollback failed: %w", cleanupErr)
				}
			}
			return serviceStatus{}, fmt.Errorf("bootstrap failed; service state requires readback: %w", err)
		}
	} else if job.pid == 0 {
		// Explicit install may restart a confirmed stopped, unchanged own
		// service. No force flag: a concurrently started job stays running.
		// Missing or ambiguous state is not evidence that a job is stopped.
		if !job.inactive {
			return serviceStatus{}, errors.New("loaded service activity is unknown; leaving it alone")
		}
		currentFile, currentExists, readErr := readMacServiceFile(spec)
		if readErr != nil || !currentExists || !bytes.Equal(currentFile, content) {
			return serviceStatus{}, errors.New("service definition changed; leaving it alone")
		}
		job, err = c.inspectMacServiceJob(ctx, spec)
		if err != nil {
			return serviceStatus{}, err
		}
		if !job.loaded || !job.identity || (job.pid == 0 && !job.inactive) {
			return serviceStatus{}, errors.New("service activity changed or unknown; leaving it alone")
		}
		if job.inactive {
			bootAt = c.deps.Now()
			if _, err = c.deps.CommandOutput(ctx, "launchctl", "kickstart", macServiceTarget(spec)); err != nil {
				return serviceStatus{}, fmt.Errorf("kickstart failed; definition retained: %w", err)
			}
		}
	}
	spec.status.Installed = true
	deadline := c.deps.Now().Add(opts.timeout)
	for {
		if err := ctx.Err(); err != nil {
			return serviceStatus{}, err
		}
		job, err = c.inspectMacServiceJob(ctx, spec)
		if err != nil {
			return serviceStatus{}, err
		}
		st, err := c.inspectDaemon(ctx)
		if err != nil {
			return serviceStatus{}, err
		}
		// A freshly bootstrapped daemon can write its run-file before /healthz
		// answers. Wait read-only until it is ready; never report unknown as
		// success or issue another start while observing this attempt.
		if st.State == stateReady || (st.State == stateNotReady && st.owned) {
			if err := c.validateMacServiceDaemon(st, spec); err != nil {
				return serviceStatus{}, err
			}
		} else if st.State == stateStale && c.deps.ProcessAlive(st.PID) {
			return serviceStatus{}, errors.New("live daemon identity conflicts with service; definition retained")
		}
		if job.loaded && !job.identity {
			return serviceStatus{}, errors.New("loaded service command or environment differs; leaving it alone")
		}
		spec.status.Loaded, spec.status.Daemon = job.loaded, st
		if job.loaded && (opts.noWait || (st.State == stateReady && job.pid > 1 &&
			(job.pid == st.PID || verifiedServeWatchMarker(spec.status.Daemon.RunFile, job.pid, bootAt)))) {
			return spec.status, nil
		}
		if !c.deps.Now().Before(deadline) {
			return serviceStatus{}, errors.New("service not yet verified ready; definition retained for status/uninstall")
		}
		c.deps.Sleep(250 * time.Millisecond)
	}
}

func (c *commandContext) uninstallMacService(ctx context.Context, opts macServiceOptions) (serviceStatus, error) {
	spec, err := c.macServiceSpec(0)
	if err != nil {
		return serviceStatus{}, err
	}
	unlock, err := lockMacService(ctx, spec)
	if err != nil {
		return serviceStatus{}, err
	}
	defer unlock()
	content, exists, err := readMacServiceFile(spec)
	if err != nil {
		return serviceStatus{}, err
	}
	if exists {
		spec, err = installedMacServiceSpec(spec, content)
		if err != nil {
			return serviceStatus{}, err
		}
	}
	job, err := c.inspectMacServiceJob(ctx, spec)
	if err != nil {
		return serviceStatus{}, err
	}
	if job.loaded && !exists {
		return serviceStatus{}, errors.New("launchd service is loaded without our definition; leaving it alone")
	}
	if job.loaded {
		if !job.identity || (job.pid == 0 && !job.inactive) {
			return serviceStatus{}, errors.New("loaded service identity or activity unknown; leaving it alone")
		}
		st, err := c.inspectDaemon(ctx)
		if err != nil {
			return serviceStatus{}, err
		}
		if err := c.validateMacServiceDaemon(st, spec); err != nil {
			return serviceStatus{}, err
		}
		stoppedOwnedDaemon := false
		// A watcher can observe an app-owned daemon without owning it.
		// Only the matching service PID may request a guarded daemon stop.
		if job.pid > 1 && (st.State == stateStopped || st.State == stateStale) {
			return serviceStatus{}, errors.New("service process is running without a verified daemon; wait for its state before uninstall")
		}
		if job.pid > 1 && job.pid != st.PID && !verifiedServeWatchMarker(st.RunFile, job.pid, time.Time{}) {
			return serviceStatus{}, errors.New("service watcher attachment is unverified; leaving it alone")
		}
		if job.pid > 1 && job.pid == st.PID && st.State != stateStopped && st.State != stateStale {
			if err := c.stopExactMacServiceDaemon(ctx, st, spec); err != nil {
				return serviceStatus{}, err
			}
			// ao stop may report a clean run-file removal before the daemon
			// has fully drained. Do not bootout an alive process behind it.
			deadline := c.deps.Now().Add(opts.timeout)
			for c.deps.ProcessAlive(job.pid) {
				if err := ctx.Err(); err != nil {
					return serviceStatus{}, err
				}
				if !c.deps.Now().Before(deadline) {
					return serviceStatus{}, errors.New("daemon is still draining; definition retained")
				}
				c.deps.Sleep(250 * time.Millisecond)
			}
			stoppedOwnedDaemon = true
		}
		// Re-read the exact definition and loaded owner after the guarded stop.
		latest, stillExists, err := readMacServiceFile(spec)
		if err != nil || !stillExists || !bytes.Equal(latest, content) {
			return serviceStatus{}, errors.New("service definition changed; leaving it alone")
		}
		current, err := c.inspectMacServiceJob(ctx, spec)
		if err != nil {
			return serviceStatus{}, err
		}
		// After the direct daemon has exited, even the same numeric PID can
		// belong to a replacement. Never bootout a reappeared active job.
		if stoppedOwnedDaemon && current.loaded && !current.inactive {
			return serviceStatus{}, errors.New("service restarted or activity is unknown after guarded stop; definition retained")
		}
		if current.loaded && (!current.identity || (current.pid == 0 && !current.inactive) || (current.pid > 1 && current.pid != job.pid)) {
			return serviceStatus{}, errors.New("service process changed during uninstall; definition retained")
		}
		if current.loaded {
			if _, err = c.deps.CommandOutput(ctx, "launchctl", "bootout", macServiceTarget(spec)); err != nil {
				return serviceStatus{}, fmt.Errorf("bootout failed; definition retained: %w", err)
			}
		}
		deadline := c.deps.Now().Add(min(opts.timeout, macServiceGoneWait))
		for {
			if err := ctx.Err(); err != nil {
				return serviceStatus{}, err
			}
			job, err = c.inspectMacServiceJob(ctx, spec)
			if err != nil {
				return serviceStatus{}, err
			}
			if !job.loaded {
				break
			}
			if !c.deps.Now().Before(deadline) {
				return serviceStatus{}, errors.New("launchd still lists service; definition retained")
			}
			c.deps.Sleep(250 * time.Millisecond)
		}
	}
	if exists {
		if err := removeExactMacServiceFile(spec, content); err != nil {
			return serviceStatus{}, err
		}
	}
	spec.status.Daemon, err = c.inspectDaemon(ctx)
	return spec.status, err
}
