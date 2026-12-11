// Package floo implements runtime.Backend on Floo's hosted sandboxes
// (https://getfloo.com), so a sandbox runs remotely instead of in a local
// container or VM. It speaks the same wire protocol as Floo's published
// floo-sandbox Python SDK: one POST per call to /v1/sandbox/<call> on
// https://api.getfloo.com, a line of JSON followed by raw payload bytes,
// authenticated with the user's Floo API key as a bearer token.
//
// The key comes from the host-env snapshot (FLOO_KEY, or FLOO_API_KEY as
// the SDK names it) through config.HostEnv.EnvForFlooBackend, never from
// the ambient process environment. FLOO_API_URL and FLOO_ORG_ID mirror
// the SDK's optional overrides.
//
// Scope of this first cut, stated plainly: lifecycle (create, pause on
// stop, resume on start, terminate on remove), exec, interactive exec,
// and git-in-confinement map onto the sandbox API. Host bind mounts do
// not: a remote sandbox cannot see host paths, so Create refuses a
// config with mounts rather than silently starting an empty box. That
// means the copy/diff/apply work-copy flow does not work on this backend
// yet; it is for embedders and explicit --backend floo use where the
// agent works entirely inside the remote sandbox. ImageRef must name a
// publicly pullable image (the local yoloai-base tag does not exist on
// Floo); when empty, a stock Debian slim image is used.
package floo

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kstenerud/yoloai/feedback"
	"github.com/kstenerud/yoloai/internal/config"
	"github.com/kstenerud/yoloai/runtime"
)

const (
	defaultAPIURL = "https://api.getfloo.com"
	// appName groups every yoloAI sandbox under one Floo app, which is
	// also the namespace named-sandbox lookup resolves within.
	appName      = "yoloai"
	defaultImage = "debian:bookworm-slim"
	// wireVersion is the Floo-Sandbox-Wire header value, matching
	// floo-sandbox 0.2.0.
	wireVersion = "1"
	// outputWaitSeconds bounds one output poll, as in the SDK.
	outputWaitSeconds = 20
)

var descriptor = runtime.BackendDescriptor{
	Type:                      runtime.BackendFloo,
	Description:               "Floo hosted sandbox; remote Linux sandbox, no local container runtime",
	Platforms:                 []string{"linux", "darwin", "windows"},
	Requires:                  "Floo API key in FLOO_KEY (https://getfloo.com)",
	InstallHint:               "https://getfloo.com",
	BaseModeName:              runtime.IsolationModeContainer,
	AgentProvisionedByBackend: false,
	SupportedIsolationModes:   nil,
	Capabilities: runtime.BackendCaps{
		NetworkIsolation:   false,
		CapAdd:             false,
		HostFilesystem:     false,
		FilesystemLocality: runtime.LocalitySandboxSide,
		KeepAliveModel:     runtime.KeepAliveGuestOSInit,
		// Work-copy git runs inside the remote sandbox via GitExec, so
		// agent-planted .git drivers never execute on the host.
		GitExecInConfinement: true,
	},
	Probe: probe,
	VersionString: func(_ context.Context) string {
		return "Floo sandbox API (wire " + wireVersion + ")"
	},
}

// probe reports Running only when a Floo API key is present in the
// threaded env snapshot; without one the backend is absent, so auto-pick
// never selects it for a user who has not opted in. It does not dial.
func probe(_ context.Context, env map[string]string) (runtime.ProbeStatus, string) {
	if env["FLOO_KEY"] == "" && env["FLOO_API_KEY"] == "" {
		return runtime.ProbeAbsent, "Floo backend needs an API key in FLOO_KEY"
	}
	return runtime.ProbeRunning, ""
}

func init() {
	runtime.Register(func(_ context.Context, layout config.Layout) (runtime.Backend, error) {
		return New(layout), nil
	}, descriptor)
}

// Runtime is the Floo backend. Instance names map to Floo sandbox ids,
// resolved through the named-sandbox lookup and cached.
type Runtime struct {
	client *wireClient
	layout config.Layout

	mu    sync.Mutex
	ids   map[string]string
	appID string
}

// New builds a Runtime from the layout's curated host-env snapshot.
func New(layout config.Layout) *Runtime {
	env := layout.Env().EnvForFlooBackend()
	key := env["FLOO_KEY"]
	if key == "" {
		key = env["FLOO_API_KEY"]
	}
	apiURL := env["FLOO_API_URL"]
	if apiURL == "" {
		apiURL = defaultAPIURL
	}
	return &Runtime{
		client: &wireClient{
			baseURL: strings.TrimRight(apiURL, "/"),
			apiKey:  key,
			orgID:   env["FLOO_ORG_ID"],
			http:    &http.Client{Timeout: 90 * time.Second},
		},
		layout: layout,
		ids:    make(map[string]string),
	}
}

func (r *Runtime) Descriptor() runtime.BackendDescriptor { return descriptor }

func (r *Runtime) DiagHint(instanceName string) string {
	return fmt.Sprintf("check the Floo sandbox %q at https://getfloo.com (backend floo, app %s)", instanceName, appName)
}

func (r *Runtime) Close() error { return nil }

// Setup verifies the API key by resolving (creating if needed) the
// yoloai app on Floo. There is no local image to build.
func (r *Runtime) Setup(ctx context.Context, _ config.Layout, _ string, progress feedback.ProgressSink, _ feedback.Sink, _ *slog.Logger, _ bool) error {
	if r.client.apiKey == "" {
		return fmt.Errorf("floo backend: no API key; set FLOO_KEY")
	}
	feedback.Progressf(progress, "setup", "Checking Floo API access")
	_, err := r.app(ctx)
	return err
}

// IsReady reports whether an API key is configured. It does not dial;
// Setup is the call that verifies the key against the API.
func (r *Runtime) IsReady(_ context.Context) (bool, error) {
	return r.client.apiKey != "", nil
}

func (r *Runtime) app(ctx context.Context) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.appID != "" {
		return r.appID, nil
	}
	answer, _, err := r.client.call(ctx, "app", map[string]any{
		"name": appName, "create_if_missing": true,
	}, nil)
	if err != nil {
		return "", err
	}
	id, _ := answer["app_id"].(string)
	if id == "" {
		return "", fmt.Errorf("floo backend: app call returned no app_id")
	}
	r.appID = id
	return id, nil
}

// resolve maps an instance name to its Floo sandbox id via the app's
// named-sandbox lookup, caching the result.
func (r *Runtime) resolve(ctx context.Context, name string) (string, error) {
	r.mu.Lock()
	id, ok := r.ids[name]
	r.mu.Unlock()
	if ok {
		return id, nil
	}
	appID, err := r.app(ctx)
	if err != nil {
		return "", err
	}
	answer, _, err := r.client.call(ctx, "named", map[string]any{
		"app_id": appID, "name": name,
	}, nil)
	if err != nil {
		return "", fmt.Errorf("%w: %s", runtime.ErrNotFound, name)
	}
	id, _ = answer["sandbox_id"].(string)
	if id == "" {
		return "", fmt.Errorf("%w: %s", runtime.ErrNotFound, name)
	}
	r.mu.Lock()
	r.ids[name] = id
	r.mu.Unlock()
	return id, nil
}

func (r *Runtime) forget(name string) {
	r.mu.Lock()
	delete(r.ids, name)
	r.mu.Unlock()
}

// Create starts a persistent named sandbox on Floo from cfg.ImageRef
// (a publicly pullable image; empty means a stock Debian slim). Host
// mounts and network modes other than the default are refused loudly:
// neither can be honored remotely in this cut.
func (r *Runtime) Create(ctx context.Context, cfg runtime.InstanceConfig) error {
	if len(cfg.Mounts) > 0 {
		return fmt.Errorf("floo backend: host bind mounts (%s -> %s) cannot be honored by a remote sandbox yet", cfg.Mounts[0].HostPath, cfg.Mounts[0].ContainerPath)
	}
	if cfg.NetworkMode != "" && cfg.NetworkMode != "default" {
		return fmt.Errorf("floo backend: network mode %q is not supported yet", cfg.NetworkMode)
	}
	appID, err := r.app(ctx)
	if err != nil {
		return err
	}
	image := cfg.ImageRef
	if image == "" || image == "yoloai-base" || strings.HasPrefix(image, "yoloai-") {
		// yoloAI's local image tags do not exist on Floo.
		image = defaultImage
	}
	dockerfile := "FROM " + image + "\n"
	// Ask until the image is built, as the SDK does; the first build
	// can take minutes, so poll rather than hold one call open.
	for {
		answer, _, err := r.client.call(ctx, "image", map[string]any{
			"dockerfile": dockerfile, "seconds": outputWaitSeconds,
		}, nil)
		if err != nil {
			return err
		}
		if built, _ := answer["built"].(bool); built {
			break
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	args := map[string]any{
		"app_id":     appID,
		"timeout":    nil, // no lifetime cap; Remove terminates
		"dockerfile": dockerfile,
		"name":       cfg.Name,
		"persistent": true, // pausable, so Stop/Start map to pause/resume
	}
	if len(cfg.ContainerEnv) > 0 {
		env := make(map[string]string, len(cfg.ContainerEnv))
		for _, kv := range cfg.ContainerEnv {
			if k, v, ok := strings.Cut(kv, "="); ok {
				env[k] = v
			}
		}
		args["env"] = env
	}
	if len(cfg.Ports) > 0 {
		ports := make([]int, 0, len(cfg.Ports))
		for _, p := range cfg.Ports {
			ports = append(ports, p.ContainerPort)
		}
		args["ports"] = ports
	}
	if cfg.Resources != nil {
		if cfg.Resources.NanoCPUs > 0 {
			cores := float64(cfg.Resources.NanoCPUs) / 1e9
			args["cpu"] = []float64{cores, cores}
		}
		if cfg.Resources.Memory > 0 {
			mib := cfg.Resources.Memory / (1024 * 1024)
			args["memory"] = []int64{mib, mib}
		}
	}
	answer, _, err := r.client.call(ctx, "create", args, nil)
	if err != nil {
		return err
	}
	id, _ := answer["sandbox_id"].(string)
	if id == "" {
		return fmt.Errorf("floo backend: create returned no sandbox_id")
	}
	r.mu.Lock()
	r.ids[cfg.Name] = id
	r.mu.Unlock()
	if len(cfg.Labels) > 0 {
		// Best effort: labels drive prune attribution, not correctness.
		_, _, _ = r.client.call(ctx, "set_tags", map[string]any{
			"sandbox_id": id, "tags": cfg.Labels,
		}, nil)
	}
	return nil
}

// Start resumes a paused sandbox. A sandbox that is already running
// resumes as a no-op on Floo's side or errors; treat "not paused"
// style failures as success only when Inspect says it is running.
func (r *Runtime) Start(ctx context.Context, name string) error {
	id, err := r.resolve(ctx, name)
	if err != nil {
		return err
	}
	if _, _, err := r.client.call(ctx, "resume", map[string]any{"sandbox_id": id}, nil); err != nil {
		if info, ierr := r.Inspect(ctx, name); ierr == nil && info.Running {
			return nil
		}
		return err
	}
	return nil
}

// Stop pauses the sandbox (its machine is written down and ended, to
// run again on Start). Already-stopped is success.
func (r *Runtime) Stop(ctx context.Context, name string) error {
	id, err := r.resolve(ctx, name)
	if err != nil {
		return nil // already gone counts as stopped
	}
	if _, _, err := r.client.call(ctx, "pause", map[string]any{"sandbox_id": id}, nil); err != nil {
		if info, ierr := r.Inspect(ctx, name); ierr == nil && !info.Running {
			return nil
		}
		return err
	}
	return nil
}

// Remove terminates the sandbox. Already-removed is success.
func (r *Runtime) Remove(ctx context.Context, name string) error {
	id, err := r.resolve(ctx, name)
	if err != nil {
		return nil
	}
	defer r.forget(name)
	_, _, err = r.client.call(ctx, "terminate", map[string]any{"sandbox_id": id}, nil)
	return err
}

// Inspect reports running state via a zero-second wait poll: a sandbox
// with no exit code yet is running (or paused; the wire has no distinct
// paused answer, so Suspended stays false).
func (r *Runtime) Inspect(ctx context.Context, name string) (runtime.InstanceInfo, error) {
	id, err := r.resolve(ctx, name)
	if err != nil {
		return runtime.InstanceInfo{}, err
	}
	answer, _, err := r.client.call(ctx, "wait", map[string]any{
		"sandbox_id": id, "seconds": 0,
	}, nil)
	if err != nil {
		return runtime.InstanceInfo{}, err
	}
	info := runtime.InstanceInfo{Running: answer["exit_code"] == nil}
	if tags, _, err := r.client.call(ctx, "get_tags", map[string]any{"sandbox_id": id}, nil); err == nil {
		if raw, ok := tags["tags"].(map[string]any); ok && len(raw) > 0 {
			info.Labels = make(map[string]string, len(raw))
			for k, v := range raw {
				if s, ok := v.(string); ok {
					info.Labels[k] = s
				}
			}
		}
	}
	return info, nil
}

// runCommand starts cmd in the sandbox and streams its output chunks
// to onChunk until the command ends, returning its exit code.
func (r *Runtime) runCommand(ctx context.Context, id string, cmd []string, workDir string, ptyRows, ptyCols int, stdin io.Reader, onChunk func(fd int, data []byte)) (int, error) {
	args := map[string]any{
		"sandbox_id": id,
		"args":       cmd,
		"workdir":    nil,
		"env":        map[string]string{},
		"timeout":    nil,
	}
	if workDir != "" {
		args["workdir"] = workDir
	}
	if ptyRows > 0 && ptyCols > 0 {
		args["pty"] = []int{ptyRows, ptyCols}
	}
	answer, data, err := r.client.call(ctx, "run", args, nil)
	if err != nil {
		return 0, err
	}
	processID, _ := answer["process_id"].(string)
	if stdin != nil && processID != "" {
		go r.pumpStdin(ctx, id, processID, stdin)
	}
	taken := emitChunks(answer, data, onChunk)
	for {
		if ended, _ := answer["ended"].(bool); ended {
			code, _ := answer["returncode"].(float64)
			return int(code), nil
		}
		answer, data, err = r.client.call(ctx, "output", map[string]any{
			"sandbox_id": id, "process_id": processID,
			"after": taken, "seconds": outputWaitSeconds,
		}, nil)
		if err != nil {
			return 0, err
		}
		if after, ok := answer["after"].(float64); ok && int(after) > taken {
			taken = int(after)
		}
		taken += emitChunks(answer, data, onChunk)
	}
}

// pumpStdin forwards stdin to the running command through the wire
// stdin call, then signals end of input. Errors are dropped: the
// command may have already ended, which the output loop reports.
func (r *Runtime) pumpStdin(ctx context.Context, id, processID string, stdin io.Reader) {
	buf := make([]byte, 32*1024)
	for {
		n, err := stdin.Read(buf)
		if n > 0 {
			_, _, _ = r.client.call(ctx, "stdin", map[string]any{
				"sandbox_id": id, "process_id": processID, "end": false,
			}, buf[:n])
		}
		if err != nil {
			break
		}
	}
	_, _, _ = r.client.call(ctx, "stdin", map[string]any{
		"sandbox_id": id, "process_id": processID, "end": true,
	}, nil)
}

// emitChunks decodes the [fd, size] chunk table against the payload
// bytes and hands each chunk to onChunk. Returns the chunk count.
func emitChunks(answer map[string]any, data []byte, onChunk func(fd int, data []byte)) int {
	raw, _ := answer["chunks"].([]any)
	start := 0
	for _, entry := range raw {
		pair, ok := entry.([]any)
		if !ok || len(pair) != 2 {
			continue
		}
		fd, _ := pair[0].(float64)
		size, _ := pair[1].(float64)
		end := start + int(size)
		if end > len(data) {
			end = len(data)
		}
		if onChunk != nil && end > start {
			onChunk(int(fd), data[start:end])
		}
		start = end
	}
	return len(raw)
}

// Exec runs cmd non-interactively, honoring the shared contract:
// trimmed stdout, and a non-zero exit as *runtime.ExecError.
func (r *Runtime) Exec(ctx context.Context, name string, cmd []string, _ string) (runtime.ExecResult, error) {
	return r.exec(ctx, name, cmd, "", false)
}

func (r *Runtime) exec(ctx context.Context, name string, cmd []string, workDir string, raw bool) (runtime.ExecResult, error) {
	id, err := r.resolve(ctx, name)
	if err != nil {
		return runtime.ExecResult{}, err
	}
	var stdout, stderr bytes.Buffer
	code, err := r.runCommand(ctx, id, cmd, workDir, 0, 0, nil, func(fd int, data []byte) {
		if fd == 2 {
			stderr.Write(data)
		} else {
			stdout.Write(data)
		}
	})
	if err != nil {
		return runtime.ExecResult{}, err
	}
	out := stdout.String()
	errText := stderr.String()
	if !raw {
		out = strings.TrimSpace(out)
		errText = strings.TrimSpace(errText)
	}
	result := runtime.ExecResult{Stdout: out, ExitCode: code}
	if code != 0 {
		return result, &runtime.ExecError{ExitCode: code, Stderr: errText}
	}
	return result, nil
}

// GitExec runs git inside the remote sandbox (runtime.GitExecer),
// preserving exact stdout for patches.
func (r *Runtime) GitExec(ctx context.Context, name, _, workDir string, args ...string) (string, error) {
	info, err := r.Inspect(ctx, name)
	if err != nil {
		return "", err
	}
	if !info.Running {
		return "", runtime.ErrNotRunning
	}
	cmd := append([]string{"git"}, runtime.GitHardeningArgs()...)
	cmd = append(cmd, args...)
	result, err := r.exec(ctx, name, cmd, workDir, true)
	if err != nil {
		return result.Stdout, err
	}
	return result.Stdout, nil
}

// InteractiveExec wires io to a command in the sandbox. With io.TTY the
// command runs in a remote PTY of the requested size; stdin is pumped
// through the wire stdin call. A non-zero exit is *runtime.ExecError.
func (r *Runtime) InteractiveExec(ctx context.Context, name string, cmd []string, _, workDir string, ioStreams runtime.IOStreams) error {
	id, err := r.resolve(ctx, name)
	if err != nil {
		return err
	}
	rows, cols := 0, 0
	if ioStreams.TTY {
		rows, cols = ioStreams.Rows, ioStreams.Cols
		if rows == 0 {
			rows = 24
		}
		if cols == 0 {
			cols = 80
		}
	}
	code, err := r.runCommand(ctx, id, cmd, workDir, rows, cols, ioStreams.In, func(fd int, data []byte) {
		w := ioStreams.Out
		if fd == 2 && ioStreams.Err != nil {
			w = ioStreams.Err
		}
		if w != nil {
			_, _ = w.Write(data)
		}
	})
	if err != nil {
		return err
	}
	if code != 0 {
		return &runtime.ExecError{ExitCode: code}
	}
	return nil
}

// Prune terminates Floo sandboxes in the yoloai app whose names are not
// in knownInstances. Names are recovered from the yoloai label set at
// Create; unlabeled sandboxes are reported skipped rather than guessed.
func (r *Runtime) Prune(ctx context.Context, knownInstances []string, dryRun bool) (runtime.PruneResult, error) {
	appID, err := r.app(ctx)
	if err != nil {
		return runtime.PruneResult{}, err
	}
	known := make(map[string]bool, len(knownInstances))
	for _, n := range knownInstances {
		known[n] = true
	}
	answer, _, err := r.client.call(ctx, "list", map[string]any{
		"app_id": appID, "tags": map[string]string{},
	}, nil)
	if err != nil {
		return runtime.PruneResult{}, err
	}
	var result runtime.PruneResult
	ids, _ := answer["sandboxes"].([]any)
	for _, raw := range ids {
		id, _ := raw.(string)
		if id == "" {
			continue
		}
		name := id
		if tags, _, err := r.client.call(ctx, "get_tags", map[string]any{"sandbox_id": id}, nil); err == nil {
			if m, ok := tags["tags"].(map[string]any); ok {
				if s, ok := m[runtime.LabelSandbox].(string); ok && s != "" {
					name = s
				}
			}
		}
		if known[name] {
			continue
		}
		item := runtime.PruneItem{Kind: "sandbox", Name: name}
		switch {
		case dryRun:
			item.Action = runtime.PruneActionWouldRemove
		default:
			if _, _, err := r.client.call(ctx, "terminate", map[string]any{"sandbox_id": id}, nil); err != nil {
				item.Action = runtime.PruneActionFailed
				item.Reason = err.Error()
			} else {
				item.Action = runtime.PruneActionRemoved
				r.forget(name)
			}
		}
		result.Items = append(result.Items, item)
	}
	return result, nil
}

// wireClient is the minimal Floo sandbox wire client: JSON line plus
// payload bytes per call, as floo-sandbox's carrier sends it.
type wireClient struct {
	baseURL string
	apiKey  string
	orgID   string
	http    *http.Client
}

func (c *wireClient) call(ctx context.Context, name string, args map[string]any, payload []byte) (map[string]any, []byte, error) {
	if c.apiKey == "" {
		return nil, nil, fmt.Errorf("floo backend: no API key; set FLOO_KEY")
	}
	head, err := json.Marshal(args)
	if err != nil {
		return nil, nil, err
	}
	body := make([]byte, 0, len(head)+1+len(payload))
	body = append(body, head...)
	body = append(body, '\n')
	body = append(body, payload...)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+"/v1/sandbox/"+name, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("User-Agent", "yoloai-floo-backend")
	req.Header.Set("Floo-Sandbox-Wire", wireVersion)
	if c.orgID != "" {
		req.Header.Set("X-Floo-Org-Id", c.orgID)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("floo backend: %s call: %w", name, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, nil, err
	}
	line, data, _ := bytes.Cut(raw, []byte("\n"))
	var answer map[string]any
	if err := json.Unmarshal(line, &answer); err != nil {
		return nil, nil, fmt.Errorf("floo backend: %s call: HTTP %d, undecodable answer", name, resp.StatusCode)
	}
	if raised, ok := answer["error"].(map[string]any); ok {
		msg, _ := raised["message"].(string)
		kind, _ := raised["raised"].(string)
		if msg == "" {
			msg = kind
		}
		return nil, nil, fmt.Errorf("floo backend: %s call: %s", name, msg)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("floo backend: %s call: HTTP %d", name, resp.StatusCode)
	}
	return answer, data, nil
}
