package executor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

func (r *ContainerExecutor) runAttempt(
	ctx context.Context,
	job Job,
	writer *redactingWriter,
	callbacks Callbacks,
	attempt int,
	imageID *string,
	hostnameOverride string,
) (result error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cleanupErr != nil {
		return r.cleanupErr
	}
	stage := r.stages[job.stageVolume]
	if (job.stageVolume != "" && stage.access != stageWritable) ||
		(job.artifactVolume != "" && r.stages[job.artifactVolume].access == 0) {
		return ErrInvalidStepExecution
	}
	timeout := job.timeout
	stepCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	writer.cancel = cancel
	if err := r.requirePIDLimit(stepCtx); err != nil {
		r.reconcile = true
		if stepCtx.Err() != nil {
			return stepContextError(stepCtx)
		}
		return err
	}
	if *imageID == "" {
		var err error
		*imageID, err = r.prepareImage(stepCtx, job.containerImage)
		if err != nil {
			r.reconcile = true
			if stepCtx.Err() != nil {
				return stepContextError(stepCtx)
			}
			return err
		}
	}
	nonce := make([]byte, 12)
	if _, err := rand.Read(nonce); err != nil {
		return fmt.Errorf("name attempt: %w", err)
	}
	name := "durpdeploy-agent-" + hex.EncodeToString(nonce)
	cidfile := ""
	if r.nativePodman() {
		cidfile = filepath.Join(r.clientHome, name+".cid")
	}
	defer func() {
		if result != nil {
			r.reconcile = true
		}
		cleanupCtx, cleanupCancel := context.WithTimeout(
			context.WithoutCancel(stepCtx),
			10*time.Second,
		)
		defer cleanupCancel()
		if err := r.removeAttempt(cleanupCtx, name, cidfile); err != nil {
			r.cleanupErr = err
			result = errors.Join(result, err)
		}
		result = errors.Join(result, writer.flush())
	}()
	args := []string{
		"run", "--interactive", "--pull=never", "--name=" + name,
		"--label=io.durpdeploy.agent=" + r.namespace,
		"--label=io.durpdeploy.attempt=" + name,
		"--network=none", "--read-only", "--cap-drop=ALL",
		"--security-opt=no-new-privileges", "--user=65534:65534",
		fmt.Sprintf("--tmpfs=/tmp:rw,nosuid,nodev,size=%d,mode=1777", r.policy.Container.TmpfsBytes),
		"--env=HOME=/tmp", "--env=TERM=dumb", "--workdir=/tmp",
		fmt.Sprintf("--pids-limit=%d", r.policy.Container.PIDs), "--log-driver=none",
	}
	if r.runtime == agentproto.RuntimePodman {
		if cidfile != "" {
			args = append(args, "--cidfile="+cidfile)
		}
		args = append(
			args,
			"--image-volume=ignore",
			"--http-proxy=false",
			"--seccomp-policy=default",
			"--security-opt=seccomp="+podmanSeccompProfile,
		)
	} else {
		args = append(args, "--security-opt=seccomp=builtin")
	}
	if job.stageVolume != "" {
		mount := job.stageVolume + ":/stage:rw,nocopy"
		if r.runtime == agentproto.RuntimePodman {
			mount += ",noexec,nosuid,nodev,z"
		}
		args = append(args, "--volume="+mount)
	}
	if job.artifactVolume != "" {
		mount := job.artifactVolume + ":/artifacts:ro,nocopy"
		if r.runtime == agentproto.RuntimePodman {
			mount += ",noexec,nosuid,nodev,z"
		}
		args = append(args, "--volume="+mount)
	}
	names := make([]string, 0, len(job.environment))
	for name := range job.environment {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		args = append(args, "--env", name)
	}
	args = append(args, "--entrypoint="+string(job.interpreter), *imageID)
	switch job.interpreter {
	case InterpreterBash:
		args = append(args, "-s")
	case InterpreterPwsh:
		// stdin command mode evaluates statements separately. Stage the complete
		// script in the container's private tmpfs and preserve -File exit semantics.
		args = append(
			args,
			"-NoLogo",
			"-NoProfile",
			"-NonInteractive",
			"-Command",
			`$ErrorActionPreference = 'Stop'; [IO.File]::WriteAllText('/tmp/durpdeploy-step.ps1', [Console]::In.ReadToEnd()); & "$PSHOME/pwsh" -NoLogo -NoProfile -NonInteractive -File /tmp/durpdeploy-step.ps1; exit $LASTEXITCODE`,
		)
	case InterpreterPython3:
		args = append(args, "-")
	}
	cmd := r.command(stepCtx, args...)
	for _, name := range names {
		cmd.Env = append(cmd.Env, name+"="+job.environment[name])
	}
	cmd.Stdout, cmd.Stderr = writer, writer
	setPgid(cmd)
	if err := writer.write(fmt.Sprintf(
		"Execution location: target=agent host=%q mode=container runtime=%q container=%q image=%q interpreter=%q attempt=%d\n",
		writer.scrubber.Scrub(configuredExecutionHostname(hostnameOverride, r.hostname)), r.runtime,
		name, *imageID, job.interpreter, attempt,
	)); err != nil {
		return err
	}
	if stage.session != nil && !r.claimKeeperRunning(stepCtx, stage.session) {
		return errors.New("staging keeper did not retain the claim workspace")
	}
	cmd.Stdin = strings.NewReader(job.scriptBody)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start container client: %w", errors.Join(err, stepContextError(stepCtx)))
	}
	if callbacks.trackProcessGroup != nil {
		callbacks.trackProcessGroup(cmd.Process.Pid)
		if callbacks.untrackProcessGroup != nil {
			defer callbacks.untrackProcessGroup()
		}
	}
	err := cmd.Wait()
	if stepCtx.Err() != nil {
		killProcessGroup(cmd.Process.Pid)
	}
	// A killed client does not prove a killed container; removal always runs above.
	if err != nil {
		if stepCtx.Err() != nil {
			return fmt.Errorf("container step interrupted: %w", stepContextError(stepCtx))
		}
		if writeErr := writer.write(
			fmt.Sprintf(
				"step %q: attempt %d failed: %v\n",
				job.name,
				attempt,
				err,
			),
		); writeErr != nil {
			return writeErr
		}
		return fmt.Errorf(
			"container interpreter %s failed or is missing in the image: %w",
			job.interpreter,
			err,
		)
	}
	if stage.session != nil && cidfile != "" && stepCtx.Err() == nil {
		raw, err := os.ReadFile(cidfile)
		id := strings.TrimSpace(string(raw))
		if err == nil && r.workloadExited(stepCtx, id, name) {
			// The private PID namespace is gone. The helper may now fill its
			// bounded output pipe while explicit attempt removal completes.
			stage.session.requestExport()
		}
	}
	return nil
}

func (r *ContainerExecutor) removeAttempt(ctx context.Context, name, cidfile string) error {
	if cidfile != "" {
		raw, err := os.ReadFile(cidfile)
		if err == nil {
			id := strings.TrimSpace(string(raw))
			unlinkErr := os.Remove(cidfile)
			if validPodmanID(id) {
				return errors.Join(r.removePodmanID(ctx, id), unlinkErr)
			}
			return errors.Join(r.remove(ctx, name), unlinkErr)
		}
	}
	return r.remove(ctx, name)
}

// Resolve mutable tags once, reject image volumes on both engines, and run the
// inspected immutable image ID. A concurrent tag replacement cannot add mounts.
func (r *ContainerExecutor) prepareImage(
	ctx context.Context,
	image string,
) (string, error) {
	if inspected, ok := r.podmanInspectImage(ctx, image); ok {
		if len(inspected.Config.Volumes) > 0 {
			return "", fmt.Errorf("image declares writable volumes: %w", ErrInvalidStepExecution)
		}
		return inspected.ID, nil
	}
	inspect := func() ([]byte, error) { return r.command(ctx, "image", "inspect", image).Output() }
	raw, err := inspect()
	if err != nil {
		if err := r.command(ctx, "pull", "--quiet", image).Run(); err != nil {
			return "", fmt.Errorf("pull image: %w", err)
		}
		raw, err = inspect()
		if err != nil {
			return "", fmt.Errorf("inspect pulled image: %w", err)
		}
	}
	var images []struct {
		ID     string
		Config struct{ Volumes map[string]json.RawMessage }
	}
	if err := json.Unmarshal(
		raw,
		&images,
	); err != nil || len(images) != 1 ||
		images[0].ID == "" {
		return "", ErrInvalidStepExecution
	}
	if len(images[0].Config.Volumes) > 0 {
		return "", fmt.Errorf(
			"image declares writable volumes: %w",
			ErrInvalidStepExecution,
		)
	}
	return images[0].ID, nil
}
