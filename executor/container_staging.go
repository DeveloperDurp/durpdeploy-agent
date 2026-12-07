package executor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

const stagingHelperImage = "docker.io/library/alpine@sha256:ce64758a109eb420d874a118f87920e625e12d3634e03b4a5573fd9f6e5d3507"
const quietFlag = "--quiet"

type stageAccess uint8

const (
	stageWritable stageAccess = iota + 1
	stageReadOnly
)

type ownedStage struct {
	access  stageAccess
	session *stagingSession
}

type ContainerStage struct {
	Volume   string
	volume   string
	keeper   string
	keeperID string
	importer string
	runner   *ContainerExecutor
	session  *stagingSession
}

// NewStage imports verified input into a bounded deployment-private volume.
func (r *ContainerExecutor) NewStage(
	ctx context.Context,
	source io.Reader,
) (stage *ContainerStage, result error) {
	return r.newStage(ctx, source, false, nil)
}

// NewClaimStage imports and exports one verified, single-step claim archive.
// The successful attempt seals the workspace. Use NewStage for multiple jobs.
// The caller owns Close even if this function returns an error.
func (r *ContainerExecutor) NewClaimStage(
	ctx context.Context, source *os.File,
) (*ContainerStage, error) {
	if source == nil {
		return nil, ErrInvalidStepExecution
	}
	if _, err := source.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	return r.newStage(ctx, source, false, source)
}

// NewArtifactStage imports a verified package TAR and removes its writable
// importer before returning. Only read-only mounts retain the tmpfs contents.
// Like NewStage, the caller owns Close, including when import returns an error.
func (r *ContainerExecutor) NewArtifactStage(
	ctx context.Context,
	source io.Reader,
) (*ContainerStage, error) {
	return r.newStage(ctx, source, true, nil)
}

func (r *ContainerExecutor) newStage(
	ctx context.Context,
	source io.Reader,
	readOnly bool,
	claimArchive *os.File,
) (stage *ContainerStage, result error) {
	var nonce [12]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	name := "durpdeploy-agent-stage-" + hex.EncodeToString(nonce[:])
	capacity, entries := r.stageCapacity(readOnly)
	stage = &ContainerStage{
		Volume: name, volume: name, keeper: name + "-keeper", runner: r,
	}
	importer := stage.keeper
	if readOnly {
		stage.importer = name + "-importer"
		importer = stage.importer
	}
	r.mu.Lock()
	defer func() {
		if result != nil {
			r.reconcile = true
		}
		r.mu.Unlock()
		if result != nil {
			result = errors.Join(
				result,
				stage.Close(context.WithoutCancel(ctx)),
			)
		}
	}()
	if _, ok := r.podmanInspectImage(ctx, stagingHelperImage); !ok {
		if _, err := r.command(ctx, "image", "inspect", stagingHelperImage).
			Output(); err != nil {
			if err := r.command(ctx, "pull", quietFlag, stagingHelperImage).
				Run(); err != nil {
				return stage, err
			}
		}
	}
	options := fmt.Sprintf("noexec,nosuid,nodev,size=%d,nr_inodes=%d,uid=65534,gid=65534,mode=0755", capacity, 2*(entries+1))
	args := []string{
		"volume",
		"create",
		"--label=io.durpdeploy.agentstage=" + r.namespace,
		"--driver=local",
		"--opt=type=tmpfs",
		"--opt=device=tmpfs",
		"--opt=o=" + options,
		name,
	}
	if err := r.command(ctx, args...).Run(); err != nil {
		return stage, err
	}
	imported := false
	if claimArchive != nil && r.nativePodman() && r.policy.Container.HelperPIDs >= 4 {
		var err error
		imported, err = stage.startStagingSession(ctx, claimArchive, capacity)
		if err != nil {
			return stage, err
		}
	}
	if !imported {
		if err := stage.startKeeper(ctx, importer, "rw", capacity); err != nil {
			return stage, err
		}
		if !emptyClaimArchive(claimArchive) {
			if err := stage.importArchive(ctx, importer, source); err != nil {
				return stage, err
			}
		}
	}
	if readOnly {
		// Keep tmpfs mounted throughout the handover: detaching the last user
		// before starting the read-only keeper would discard the package.
		if err := stage.startKeeper(ctx, stage.keeper, "ro", capacity); err != nil {
			return stage, err
		}
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := r.remove(cleanupCtx, importer); err != nil {
			return stage, err
		}
	}
	if r.stages == nil {
		r.stages = make(map[string]ownedStage)
	}
	// Register access independently of the caller-visible handle: callers may
	// copy or overwrite that public value without changing volume permissions.
	access := stageWritable
	if readOnly {
		access = stageReadOnly
	}
	r.stages[name] = ownedStage{access: access, session: stage.session}
	return stage, nil
}

func emptyClaimArchive(file *os.File) bool {
	if file == nil {
		return false
	}
	// The canonical empty TAR is exactly two zero-padded 512-byte records.
	var body, empty [1024]byte
	info, err := file.Stat()
	if err != nil || info.Size() != int64(len(body)) {
		return false
	}
	_, err = file.ReadAt(body[:], 0)
	return err == nil && body == empty
}

func (s *ContainerStage) importArchive(ctx context.Context, importer string, source io.Reader) error {
	command := s.runner.command(
		ctx,
		"exec",
		"--interactive",
		importer,
		"tar",
		"-xf",
		"-",
		"-C",
		"/stage",
	)
	if _, file := source.(*os.File); file || source == nil {
		command.Stdin = source
		return command.Run()
	}
	// An arbitrary reader can stall independently of the subprocess. Keep
	// the relay out of Cmd.Wait so cancellation can release the stage.
	input, relay, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() { _ = relay.Close() }()
	command.Stdin = input
	if err := command.Start(); err != nil {
		return errors.Join(err, input.Close())
	}
	_ = input.Close()
	copied := make(chan error, 1)
	go func() {
		_, err := io.Copy(relay, source)
		_ = relay.Close()
		copied <- err
	}()
	if err := command.Wait(); err != nil {
		return err
	}
	select {
	case err := <-copied:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (r *ContainerExecutor) stageCapacity(readOnly bool) (int64, int64) {
	payloadBytes, entries := r.policy.Staging.PayloadBytes, r.policy.Staging.Entries
	if readOnly {
		payloadBytes, entries = r.policy.Artifact.ExtractedBytes, r.policy.Artifact.StagingNodes
	}
	return payloadBytes + entries*int64(os.Getpagesize()), entries
}

func (s *ContainerStage) startKeeper(ctx context.Context, name, mode string, capacity int64) error {
	args := append([]string{"run", "--detach"}, s.keeperArgs(name, mode, capacity)...)
	return s.runKeeper(ctx, name, append(args, "--entrypoint=/usr/bin/tail", stagingHelperImage, "-f", "/dev/null"))
}

func (s *ContainerStage) runKeeper(ctx context.Context, name string, args []string) error {
	raw, err := s.runner.command(ctx, args...).Output()
	if id := strings.TrimSpace(string(raw)); err == nil && name == s.keeper && validPodmanID(id) && s.runner.nativePodman() {
		s.keeperID = id
	}
	return err
}

func (s *ContainerStage) keeperArgs(name, mode string, capacity int64) []string {
	mount := s.volume + ":/stage:" + mode + ",nocopy"
	if s.runner.runtime == agentproto.RuntimePodman {
		mount += ",noexec,nosuid,nodev,z"
	}
	return []string{
		"--pull=never", "--name=" + name,
		"--label=io.durpdeploy.agent=" + s.runner.namespace,
		"--network=none", "--read-only", "--cap-drop=ALL",
		"--security-opt=no-new-privileges", "--user=65534:65534",
		fmt.Sprintf("--pids-limit=%d", s.runner.policy.Container.HelperPIDs),
		fmt.Sprintf("--memory=%d", capacity+s.runner.policy.Container.HelperMemoryOverheadBytes),
		"--cpus=" + strconv.FormatFloat(s.runner.policy.Container.HelperCPUs, 'f', -1, 64),
		"--volume=" + mount,
	}
}

func (s *ContainerStage) Export(ctx context.Context, target io.Writer) error {
	s.runner.mu.Lock()
	defer s.runner.mu.Unlock()
	if s.runner.stages[s.volume].access == 0 {
		return ErrInvalidStepExecution
	}
	if s.session != nil {
		return s.session.export(ctx, target, s.runner.policy.Staging.ArchiveBytes)
	}
	command := s.runner.command(
		ctx,
		"exec",
		s.keeper,
		"tar",
		"-cf",
		"-",
		"-C",
		"/stage",
		".",
	)
	stdout, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	if err := command.Start(); err != nil {
		return err
	}
	n, copyErr := io.Copy(target, io.LimitReader(stdout, s.runner.policy.Staging.ArchiveBytes+1))
	closeErr := stdout.Close()
	waitErr := command.Wait()
	if err := errors.Join(copyErr, closeErr, waitErr); err != nil {
		return err
	}
	if n > s.runner.policy.Staging.ArchiveBytes {
		return ErrInvalidStepExecution
	}
	return nil
}

func (s *ContainerStage) Close(ctx context.Context) error {
	s.runner.mu.Lock()
	defer s.runner.mu.Unlock()
	delete(s.runner.stages, s.volume)
	if s.session != nil {
		s.session.stop()
	}
	cleanupCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var err error
	if s.importer != "" {
		err = s.runner.remove(cleanupCtx, s.importer)
	}
	if s.keeperID != "" {
		err = errors.Join(err, s.runner.removePodmanID(cleanupCtx, s.keeperID))
	} else {
		err = errors.Join(err, s.runner.remove(cleanupCtx, s.keeper))
	}
	volumes, listErr := s.runner.command(cleanupCtx, "volume", "ls", quietFlag, "--filter=label=io.durpdeploy.agentstage="+s.runner.namespace).
		Output()
	if listErr != nil {
		err = errors.Join(err, ErrContainerCleanup)
	}
	for _, name := range strings.Fields(string(volumes)) {
		if name != s.volume {
			continue
		}
		output, removeErr := s.runner.command(cleanupCtx, "volume", "rm", s.volume).
			Output()
		if removeErr != nil {
			err = errors.Join(
				err,
				fmt.Errorf("remove staging volume: %w", ErrContainerCleanup),
			)
		}
		if removeErr == nil && strings.TrimSpace(string(output)) == s.volume {
			return s.recordCleanup(err)
		}
	}
	remaining, verifyErr := s.runner.command(cleanupCtx, "volume", "ls", quietFlag, "--filter=label=io.durpdeploy.agentstage="+s.runner.namespace).Output()
	if verifyErr != nil {
		err = errors.Join(err, ErrContainerCleanup)
	}
	for _, name := range strings.Fields(string(remaining)) {
		if name == s.volume {
			err = errors.Join(err, ErrContainerCleanup)
		}
	}
	return s.recordCleanup(err)
}

func (s *ContainerStage) recordCleanup(err error) error {
	if err != nil {
		s.runner.cleanupErr = err
	}
	return err
}

func (r *ContainerExecutor) cleanStagingVolumes(ctx context.Context) error {
	output, err := r.command(ctx, "volume", "ls", quietFlag, "--filter=label=io.durpdeploy.agentstage="+r.namespace).
		Output()
	if err != nil {
		return fmt.Errorf("list staging volumes: %w", ErrContainerCleanup)
	}
	for _, name := range strings.Fields(string(output)) {
		if err := r.command(ctx, "volume", "rm", name).
			Run(); err != nil {
			return fmt.Errorf(
				"remove orphaned staging volume: %w",
				ErrContainerCleanup,
			)
		}
	}
	remaining, err := r.command(ctx, "volume", "ls", quietFlag, "--filter=label=io.durpdeploy.agentstage="+r.namespace).Output()
	if err != nil || len(strings.Fields(string(remaining))) != 0 {
		return fmt.Errorf("confirm staging volume removal: %w", ErrContainerCleanup)
	}
	return nil
}
