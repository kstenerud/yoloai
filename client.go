// ABOUTME: Public high-level Client API (CreateSandbox, ListSandboxes, plus the
// ABOUTME: Sandbox/System sub-handles) for embedding yoloAI in Go programs.
// Package yoloai is the orchestration layer for yoloAI. Both the CLI
// (internal/cli) and external embedders use it as the entry point for
// running AI coding agents in isolated sandboxes.
//
// One Client is the entry point. It owns creation and cross-sandbox
// operations (CreateSandbox, ListSandboxes) plus the
// per-sandbox handle accessor
// Sandbox(name); per-sandbox operations (Inspect, Start, Stop, Restart, Reset,
// Destroy, Exec, Clone, and the Workdir/Network/Agent sub-handles) live on that
// *Sandbox handle, not the Client root. The backend connection is opened
// lazily on the first backend-bound operation, so ClientCreateOptions.BackendType
// is optional: a backend-less Client still serves host-only reads (Sandbox.Metadata,
// Workdir diffs, the on-disk allowlist) and, via Client.System(), cross-backend
// admin — a backend-bound op on such a Client returns ErrBackendRequired.
//
//   - System — the admin/cross-backend sub-handle (DiskUsage, Prune, BuildImage,
//     Check, …), reached only via Client.System(). Decoupled from a single
//     backend: it iterates the registered backends internally.
//
// The CLI is a thin shell over Client + System; orchestration logic lives
// here, not in internal/cli. New CLI commands should call Client/System
// methods rather than reaching into sandbox/* or runtime/* directly.
//
// Typical usage:
//
//	client, err := yoloai.NewClient(ctx, yoloai.ClientCreateOptions{
//	    DataDir:     filepath.Join(os.Getenv("HOME"), ".yoloai", "library"),
//	    HomeDir:     os.Getenv("HOME"),     // required; where ~/.claude etc. resolve
//	    BackendType: yoloai.BackendDocker,  // optional; backend-bound ops open it lazily
//	})
//	if err != nil { log.Fatal(err) }
//	defer client.Close()
//
//	sb, err := client.CreateSandbox(ctx, yoloai.SandboxCreateOptions{
//	    Name:    "myproject",
//	    Workdir: yoloai.DirSpec{Path: "/path/to/project"},
//	    Prompt:  "Fix the login bug",
//	})
//	if err != nil { log.Fatal(err) }
//	if _, err := sb.Start(ctx, yoloai.SandboxStartOptions{}); err != nil { log.Fatal(err) }
//
//	info, err := sb.Wait(ctx, yoloai.SandboxWaitOptions{For: yoloai.WaitForExit})
//	if err != nil { log.Fatal(err) }
//	if info.Status == yoloai.StatusDone {
//	    sb.Workdir().Apply(ctx, yoloai.WorkdirApplyOptions{Mode: yoloai.ApplyModeCommits})
//	}
package yoloai

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"

	"github.com/kstenerud/yoloai/feedback"
	"github.com/kstenerud/yoloai/internal/agent"
	"github.com/kstenerud/yoloai/internal/config"
	"github.com/kstenerud/yoloai/internal/orchestrator"
	"github.com/kstenerud/yoloai/runtime"
	_ "github.com/kstenerud/yoloai/runtime/apple"    // register backend
	_ "github.com/kstenerud/yoloai/runtime/docker"   // register backend
	_ "github.com/kstenerud/yoloai/runtime/floo"     // register backend
	_ "github.com/kstenerud/yoloai/runtime/podman"   // register backend
	_ "github.com/kstenerud/yoloai/runtime/seatbelt" // register backend
	_ "github.com/kstenerud/yoloai/runtime/tart"     // register backend
	"github.com/kstenerud/yoloai/store"
	"github.com/kstenerud/yoloai/yoerrors"
)

// Sentinel errors returned by Client methods. Re-exported from
// internal/orchestrator so embedders can `errors.Is` against them without
// reaching into internal packages.
var (
	// ErrSandboxExists is returned by CreateSandbox when a sandbox with the given name
	// already exists and Replace is false.
	ErrSandboxExists = orchestrator.ErrSandboxExists

	// ErrSandboxNotFound is returned by methods that operate on a named
	// sandbox when no sandbox with that name exists on disk.
	ErrSandboxNotFound = orchestrator.ErrSandboxNotFound

	// ErrContainerNotRunning is returned by methods that require a live
	// container (Exec, Attach, CaptureTerminal, SendInput, …) when the
	// sandbox exists but its container is stopped or has not been
	// recreated since the host last booted.
	ErrContainerNotRunning = orchestrator.ErrContainerNotRunning

	// ErrMissingAPIKey is returned by CreateSandbox when the selected agent
	// requires an API key (via Definition.APIKeyEnvVars) but none is set.
	ErrMissingAPIKey = orchestrator.ErrMissingAPIKey
)

// Client is the simple entry point for yoloAI operations.
// A Client is safe for concurrent use by multiple goroutines.
// Construct with NewClient.
//
// The Client is a thin factory over one Engine: it validates options, builds the
// single Engine (which owns the lazy backend connection — D74), hands out the
// Sandbox/System handles, and delegates Close. It holds no runtime of its own;
// the per-sandbox handles route backend-bound work through the Engine, which
// opens the backend on first use.
type Client struct {
	layout  config.Layout        // Q-W: DataDir-rooted path resolver; also reached by Sandbox/System handles for host-only path reads
	engine  *orchestrator.Engine // the one Engine; owns the lazy backend connection (D74)
	version string               // yoloAI version stamped into created sandboxes' environment.json
	// notices and progress are the destinations this Client was given. They
	// seed every per-call sink, so an operation never has to invent one (D145).
	notices  feedback.Sink
	progress feedback.ProgressSink
}

// NewClient creates a Client with explicit options.
// ClientCreateOptions.DataDir is REQUIRED (Q-W.5); empty is rejected.
func NewClient(ctx context.Context, opts ClientCreateOptions) (*Client, error) {
	if opts.DataDir == "" {
		return nil, fmt.Errorf("yoloai: ClientCreateOptions.DataDir is required (no implicit $HOME fallback; see development-principles.md §12)")
	}
	if opts.HomeDir == "" {
		return nil, yoerrors.NewUsageError("yoloai: ClientCreateOptions.HomeDir is required (no implicit filepath.Dir(DataDir) derivation; under the D60 bifurcation DataDir is $HOME/.yoloai/library, so its parent is not $HOME). Pass the host user's home explicitly; the CLI uses cliutil.Layout().HomeDir. See development-principles.md §12.")
	}
	principal, err := config.ParsePrincipalSegment(opts.Principal)
	if err != nil {
		return nil, yoerrors.NewUsageError("yoloai: invalid ClientCreateOptions.Principal: %v", err)
	}

	layout := config.NewLayoutFor(opts.DataDir, opts.HomeDir).WithPrincipal(principal).WithEnv(opts.Env)
	layout.SecretsStagingDir = opts.SecretsStagingDir

	logger := opts.Logger
	if logger == nil {
		// Silence, not slog.Default(). A library that reaches for the
		// process-global handler when the caller declared nothing publishes
		// wherever the runtime happens to point — an undeclared destination,
		// which is the thing D145 forbids. The CLI installs its handler in
		// cliutil.InitLogger and passes it explicitly; an embedder that wants
		// library diagnostics says so the same way.
		logger = slog.New(slog.DiscardHandler)
	}
	notices := opts.Notices
	if notices == nil {
		notices = feedback.Discard
	}
	progress := opts.Progress
	if progress == nil {
		progress = feedback.DiscardProgress
	}
	input := opts.Input
	if input == nil {
		input = bytes.NewReader(nil) // §12: empty reader, never the process's os.Stdin; embedders override, the CLI passes IOStreams
	}

	// Register file-defined agents from DataDir/agents/ before the engine is
	// constructed so that agent definitions are available to CreateSandbox.
	// A missing agents/ directory is silently ignored (D89: file-defined agents
	// are optional; existing single-data-dir assumption documented in RegisterFileAgents).
	if err := agent.RegisterFileAgents(layout.AgentsDir()); err != nil {
		return nil, fmt.Errorf("yoloai: loading file-defined agents: %w", err)
	}

	// The backend connection is NOT opened here. The Engine is built eagerly
	// from layout-only state with its runtime nil; ClientCreateOptions.BackendType
	// is optional. A backend-less Engine serves host-only reads and (via System)
	// admin without ever connecting; backend-bound ops open the runtime lazily on
	// first use or return ErrBackendRequired when BackendType is "" (D74).
	engine := orchestrator.NewEngine(opts.BackendType, logger, input, orchestrator.WithLayout(layout))
	return &Client{
		layout:   layout,
		engine:   engine,
		version:  opts.Version,
		notices:  notices,
		progress: progress,
	}, nil
}

// ErrBackendRequired is returned by backend-bound operations (Exec, Attach,
// Start, Stop, lifecycle, Clone, CreateSandbox, ListSandboxes, …) when the Client was
// constructed without ClientCreateOptions.BackendType. A backend-less Client
// still serves host-only reads (Workdir host-git, on-disk allowlist, filesystem
// readers) and, via System(), cross-backend admin. Set
// ClientCreateOptions.BackendType — resolve it at the boundary with
// yoloai.SelectBackend — to enable backend-bound ops. Re-exported from
// internal/orchestrator, where the lazy backend connection it guards now lives (D74).
var ErrBackendRequired = orchestrator.ErrBackendRequired

// ErrClosed is returned by backend-bound operations called after Close. Close is
// terminal — the Client is not reusable once closed. Detect with errors.Is.
// Re-exported from internal/orchestrator. See Close.
var ErrClosed = orchestrator.ErrClosed

// Close releases the backend connection, if one was ever opened, and terminally
// closes the Client: subsequent backend-bound operations return ErrClosed rather
// than reconnecting or running against the released connection. Idempotent — a
// second Close is a no-op. Pure host-only reads via System() and Sandbox() never
// touch the backend and remain usable after Close.
//
// Embedders MUST call Close when done with a Client. Dropping a Client without
// Close does not deterministically release the backend connection: nothing sets
// a finalizer, so a Docker/containerd client's idle sockets persist until the Go
// runtime eventually GCs the underlying fds. Long-lived hosts that create many
// Clients will leak connections without an explicit Close. (Backend-less, Tart,
// and Seatbelt Clients hold no persistent connection, so Close is a pure no-op
// for them.)
func (c *Client) Close() error {
	return c.engine.Close()
}

// Sandbox returns a sandbox-scoped handle, validating that the sandbox
// exists. A missing name is rejected with ErrSandboxNotFound here — at
// the point the caller typed the name — rather than lazily deep inside a
// later operation (F22 / §4 parse-don't-validate; the Q-G design rejected
// the GCS-style lazy handle since validation is local, not a network
// round-trip). Existence is a sandbox-directory check; a corrupt environment.json
// surfaces from the individual operation that reads it.
func (c *Client) Sandbox(name string) (*Sandbox, error) {
	if err := store.RequireSandboxDir(c.layout.SandboxDir(name)); err != nil {
		return nil, err
	}
	return &Sandbox{engine: c.engine, name: name}, nil
}

// System returns the admin sub-handle for system-level operations.
// Always non-nil; never errors. See System for the surface.
func (c *Client) System() *System {
	return &System{layout: c.layout, logger: c.engine.Logger()}
}

// ListSandboxes returns info for all sandboxes.
func (c *Client) ListSandboxes(ctx context.Context) ([]*SandboxInfo, error) {
	sis, err := c.engine.List(ctx)
	if err != nil {
		return nil, err
	}
	return sandboxInfosFromStatus(sis), nil
}

// CreateSandbox provisions a new sandbox from SandboxCreateOptions and returns a
// dormant handle for it — the container is NOT started. Call Sandbox.Start to
// launch the agent (and Sandbox.Wait to block until it finishes). The sandbox
// name is required (no auto-generation), so the returned handle is always bound
// to opts.Name.
func (c *Client) CreateSandbox(ctx context.Context, opts SandboxCreateOptions) (*Sandbox, error) {
	internal := opts.toInternal()
	internal.Version = c.version
	if internal.Notices == nil {
		internal.Notices = c.notices // seed the per-call sinks from the Client's (D145)
	}
	if internal.Progress == nil {
		internal.Progress = c.progress
	}
	if err := c.engine.EnsureSetup(ctx, c.progress, c.notices); err != nil {
		return nil, err
	}
	if _, err := c.engine.Create(ctx, internal); err != nil {
		return nil, err
	}
	return &Sandbox{engine: c.engine, name: opts.Name}, nil
}

// IOStreams names the stdio handles for interactive Client methods.
// It's a type alias for runtime.IOStreams so embedders can use the
// yoloai.IOStreams name without importing runtime directly. See
// runtime.IOStreams for the field documentation.
type IOStreams = runtime.IOStreams

// TermSize is a terminal-geometry update an embedder pushes through
// IOStreams.Resize to resize a running interactive exec. Alias for
// runtime.TermSize so embedders need not import runtime directly.
type TermSize = runtime.TermSize

// EnsureSetup performs idempotent first-run setup: scaffolds the DataDir,
// materializes safe declarative defaults (defaults/config.yaml,
// defaults/tmux.conf), builds the base image if needed, and stamps the
// library schema version. Safe to call before every sandbox operation —
// each step is a no-op once its artifact exists. Choosing non-default values
// (default backend/agent, tmux mode) is a separate concern handled by writing
// config via System.Config().Set — the library has no setup-wizard verb.
func (c *Client) EnsureSetup(ctx context.Context) error {
	return c.engine.EnsureSetup(ctx, c.progress, c.notices)
}

// --- private helpers ---

// resolveBackendFromConfig picks a default backend for System admin
// operations that aren't bound to a specific backend. Reads the user's
// container_backend preference from config and routes it through
// runtime.SelectBackend; if that backend isn't available, SelectBackend falls
// back to any other registered container backend (the warning is discarded —
// admin callers don't surface it).
func resolveBackendFromConfig(ctx context.Context, layout config.Layout) runtime.BackendType {
	var preferred runtime.BackendType
	if cfg, err := config.LoadDefaultsConfig(layout); err == nil {
		preferred = runtime.BackendType(cfg.ContainerBackend)
	}
	backend, _ := runtime.SelectBackend(ctx, preferred, "", "", layout.Env().EnvForDaemonDiscovery())
	return backend
}
