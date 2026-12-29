package executor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
	"github.com/DeveloperDurp/durpdeploy-agent/resourcepolicy"
)

var (
	ErrContainerUnavailable = errors.New("container runtime is unavailable")
	ErrContainerCleanup     = errors.New("container cleanup unconfirmed")
)

const podmanSeccompProfile = "/usr/share/containers/seccomp.json"

type ContainerConfig struct {
	// DockerHubMirror applies only to the agent-owned staging image.
	DockerHubMirror string
	Runtime         agentproto.ContainerRuntime
	SocketURL       string
	AgentID         agentproto.AgentID
	// PairingIdentity combines the stable server URL and agent certificate identity.
	PairingIdentity string
}

// ContainerExecutor owns attempts in one agent identity's runtime namespace.
// Construct it only for explicit container opt-in. Socket access is never granted
// or repaired here; the operator must supply it.
type ContainerExecutor struct {
	dockerHubMirror string
	runtime         agentproto.ContainerRuntime
	binary          string
	socketURL       string
	socketPath      string
	namespace       string
	hostname        string
	clientHome      string
	runtimeClient   *http.Client
	podmanVersion   string
	socketInfo      os.FileInfo
	mu              sync.Mutex
	cleanupErr      error
	reconcile       bool
	stages          map[string]ownedStage
	policy          resourcepolicy.Limits
}

// NewContainerExecutorWithPolicy validates and captures container resource values.
// Other resource groups retain their defaults.
func NewContainerExecutorWithPolicy(ctx context.Context, config ContainerConfig, policy resourcepolicy.Container) (*ContainerExecutor, error) {
	limits := resourcepolicy.Defaults()
	limits.Container = policy
	return NewContainerExecutorWithResourcePolicy(ctx, config, limits)
}

func NewContainerExecutor(
	ctx context.Context,
	config ContainerConfig,
) (*ContainerExecutor, error) {
	return NewContainerExecutorWithResourcePolicy(ctx, config, resourcepolicy.Defaults())
}

// NewContainerExecutorWithResourcePolicy validates and captures the full snapshot.
func NewContainerExecutorWithResourcePolicy(
	ctx context.Context,
	config ContainerConfig,
	policy resourcepolicy.Limits,
) (*ContainerExecutor, error) {
	if err := ValidateDockerHubMirror(config.DockerHubMirror); err != nil {
		return nil, err
	}
	if err := policy.Validate(); err != nil {
		return nil, err
	}
	if _, err := agentproto.ParseContainerRuntime(
		string(config.Runtime),
	); err != nil {
		return nil, err
	}
	u, err := url.Parse(config.SocketURL)
	if err != nil || u.Scheme != "unix" || u.Host != "" || u.User != nil ||
		u.RawQuery != "" ||
		u.Fragment != "" ||
		u.Opaque != "" ||
		!filepath.IsAbs(u.Path) ||
		config.AgentID == "" || config.PairingIdentity == "" {
		return nil, fmt.Errorf(
			"require an absolute local Unix socket URL and paired agent identity: %w",
			ErrContainerUnavailable,
		)
	}
	binary, err := exec.LookPath(string(config.Runtime))
	if err != nil {
		return nil, fmt.Errorf(
			"install the selected runtime client: %w",
			ErrContainerUnavailable,
		)
	}
	identity, _ := json.Marshal([]string{string(config.AgentID), config.PairingIdentity})
	digest := sha256.Sum256(identity)
	runner := &ContainerExecutor{
		dockerHubMirror: config.DockerHubMirror,
		runtime:         config.Runtime,
		binary:          binary,
		socketURL:       config.SocketURL,
		socketPath:      u.Path,
		namespace:       "agent-" + hex.EncodeToString(digest[:]),
		policy:          policy,
	}
	runner.clientHome, err = os.MkdirTemp("", "durpdeploy-runtime-client-*")
	if err != nil {
		return nil, fmt.Errorf("create private runtime client home: %w", err)
	}
	if err := os.Mkdir(
		filepath.Join(runner.clientHome, ".config"),
		0700,
	); err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	if err := runner.Ready(ctx); err != nil {
		return nil, errors.Join(err, runner.Close())
	}
	return runner, nil
}

func (r *ContainerExecutor) Runtime() agentproto.ContainerRuntime { return r.runtime }

func (r *ContainerExecutor) SocketURL() string { return r.socketURL }

// Close removes only the temporary client configuration directory created here.
func (r *ContainerExecutor) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return os.RemoveAll(r.clientHome)
}

func (r *ContainerExecutor) command(
	ctx context.Context,
	args ...string,
) *exec.Cmd {
	clientArgs := []string{
		"--host=" + r.socketURL,
		"--config=" + filepath.Join(r.clientHome, ".docker"),
	}
	if r.runtime == agentproto.RuntimePodman {
		clientArgs = []string{"--remote", "--url=" + r.socketURL}
	}
	cmd := exec.CommandContext(ctx, r.binary, append(clientArgs, args...)...)
	// A minimal client environment excludes inherited contexts, endpoints, auth
	// overrides and every deployment variable. Only run commands add selected names.
	cmd.Env = []string{
		"PATH=/usr/local/bin:/usr/bin:/bin",
		"HOME=" + r.clientHome,
		"TERM=dumb",
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

// CheckIdle rechecks the selected runtime and inventories owned resources
// before polling and starting a claim. Each workload verifies its PID
// controller against current full runtime information immediately before launch.
func (r *ContainerExecutor) CheckIdle(ctx context.Context) error {
	r.mu.Lock()
	ready := false
	if !r.reconcile && r.cleanupErr == nil && len(r.stages) == 0 && r.nativePodman() {
		probe, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
		ready = r.podmanAPIMatches(probe) && r.emptyInventory(probe) &&
			r.runtimeSocketMatches()
		cancel()
	}
	r.mu.Unlock()
	if ready {
		return nil
	}
	return r.Ready(ctx)
}

// Ready validates the runtime and confirms removal of this agent's orphaned
// attempts. A failed check stops polling; a later successful check allows recovery.
func (r *ContainerExecutor) Ready(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	r.reconcile = true
	if err := r.checkRuntime(checkCtx); err != nil {
		return err
	}
	ids, err := r.ownedContainers(checkCtx)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := r.remove(checkCtx, id); err != nil {
			r.cleanupErr = err
			return err
		}
	}
	if err := r.cleanStagingVolumes(checkCtx); err != nil {
		r.cleanupErr = err
		return err
	}
	remaining, err := r.ownedContainers(checkCtx)
	if err != nil || len(remaining) != 0 {
		r.cleanupErr = fmt.Errorf(
			"verify orphan cleanup before polling: %w",
			ErrContainerCleanup,
		)
		return r.cleanupErr
	}
	clear(r.stages)
	r.cleanupErr = nil
	r.reconcile = false
	return nil
}

func (r *ContainerExecutor) checkRuntime(ctx context.Context) error {
	info, err := os.Stat(r.socketPath)
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf(
			"check configured runtime socket and service access: %w",
			ErrContainerUnavailable,
		)
	}
	raw, err := r.runtimeInfo(ctx)
	if err != nil {
		return fmt.Errorf(
			"check runtime socket access: %w",
			ErrContainerUnavailable,
		)
	}
	if err := r.validateRuntimeInfo(raw); err != nil {
		return err
	}
	r.socketInfo = info
	return nil
}

func (r *ContainerExecutor) ownedContainers(
	ctx context.Context,
) ([]string, error) {
	raw, err := r.command(ctx, "ps", "--all", "--quiet", "--filter=label=io.durpdeploy.agent="+r.namespace).
		Output()
	if err != nil {
		return nil, fmt.Errorf("list owned attempts: %w", ErrContainerCleanup)
	}
	return strings.Fields(string(raw)), nil
}

func (r *ContainerExecutor) remove(ctx context.Context, name string) error {
	args := []string{"rm", "--force", "--volumes", name}
	if r.runtime == agentproto.RuntimePodman {
		args = []string{
			"rm",
			"--force",
			"--volumes",
			"--time=0",
			"--ignore",
			name,
		}
	}
	removed, removeErr := r.command(ctx, args...).Output()
	if removeErr == nil {
		// Docker returns the name and Podman returns the container ID.
		value := strings.TrimSpace(string(removed))
		if value == name || (validPodmanID(value) && !validPodmanID(name)) {
			return nil
		}
	}
	// A missing container is accepted only after an independent list confirms it.
	filter := "--filter=name=" + name
	if len(name) == 12 || len(name) == 64 {
		if _, err := hex.DecodeString(name); err == nil {
			filter = "--filter=id=" + name
		}
	}
	raw, err := r.command(ctx, "ps", "--all", "--quiet", filter).
		Output()
	if err != nil || strings.TrimSpace(string(raw)) != "" {
		return fmt.Errorf(
			"remove attempt and confirm absence: %w",
			ErrContainerCleanup,
		)
	}
	if removeErr != nil && ctx.Err() != nil {
		return fmt.Errorf("cleanup deadline expired: %w", ErrContainerCleanup)
	}
	return nil
}
