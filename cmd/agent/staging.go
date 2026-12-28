package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"

	runner "github.com/DeveloperDurp/durpdeploy-agent/executor"
	"github.com/DeveloperDurp/durpdeploy-agent/internal/agentclient"
	"github.com/DeveloperDurp/durpdeploy-agent/internal/staging"
	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
	"github.com/DeveloperDurp/durpdeploy-agent/resourcepolicy"
)

type jobStaging struct {
	artifactDirectory string
	artifactWorkspace *os.File
	artifactContainer *runner.ContainerStage
	directory         string
	original          os.FileInfo
	root              *os.File
	workspace         *os.File
	scripts           *os.File
	recoveryRoots     []*stagingRootRecord
	container         *runner.ContainerStage
	input             *os.File
	policy            resourcepolicy.Staging
}

func newJobStaging(
	ctx context.Context,
	client *agentclient.Client,
	claim agentproto.PollResponse,
) (*jobStaging, error) {
	input, err := client.Staging(ctx, claim, nil)
	if err != nil {
		return nil, err
	}
	parent, err := os.MkdirTemp(
		filepath.Join(client.StateDir(), "staging"),
		"claim-",
	)
	if err != nil {
		return nil, errors.Join(err, input.Close())
	}
	stage := &jobStaging{
		directory: filepath.Join(parent, "workspace"),
		input:     input,
		policy:    client.ResourcePolicy().Staging,
	}
	stage.root, err = os.Open(filepath.Join(client.StateDir(), "staging"))
	if err != nil {
		return stage, err
	}
	if err := os.Mkdir(stage.directory, 0700); err != nil {
		return stage, err
	}
	stage.original, err = os.Lstat(stage.directory)
	if err == nil {
		stage.workspace, err = os.Open(stage.directory)
	}
	return stage, err
}

func (s *jobStaging) prepareScripts(client *agentclient.Client, executor *runner.Executor) error {
	if s.root == nil {
		root, err := os.Open(filepath.Join(client.StateDir(), "staging"))
		if err != nil {
			return err
		}
		s.root = root
	}
	dir, err := os.MkdirTemp(s.root.Name(), "scripts-")
	if err != nil {
		return err
	}
	s.scripts, err = os.Open(dir)
	if err != nil {
		return err
	}
	if err := executor.EnableHostSupervisorIn(s.scripts); err != nil {
		return err
	}
	return s.recordRoots(true)
}

func (s *jobStaging) configure(
	ctx context.Context,
	executor *runner.ContainerExecutor,
	config *runner.ExecutionConfig,
) error {
	if config.Steps[0].ExecutionMode == agentproto.ExecutionContainer {
		container, err := executor.NewClaimStage(ctx, s.input)
		s.container = container
		if err != nil {
			return err
		}
		config.StageVolume = container.Volume
		return nil
	}
	if err := staging.UnpackWithPolicy(ctx, s.input, s.directory, s.policy); err != nil {
		return err
	}
	config.StageDirectory = s.directory
	return nil
}

func (s *jobStaging) prepareOutput(ctx context.Context) (_ *os.File, result error) {
	file, err := os.CreateTemp(filepath.Dir(s.directory), "output-*.tar")
	if err != nil {
		return nil, err
	}
	defer func() {
		if result != nil {
			result = errors.Join(result, file.Close())
		}
	}()
	if err := os.Remove(file.Name()); err != nil {
		return nil, err
	}
	if s.container != nil {
		if err := s.container.Export(ctx, file); err != nil {
			return nil, err
		}
	} else {
		current, err := os.Lstat(s.directory)
		if err != nil {
			return nil, err
		}
		if !os.SameFile(s.original, current) || !current.IsDir() {
			return nil, staging.ErrInvalid
		}
		if err := staging.PackWithPolicy(ctx, s.directory, file, s.policy); err != nil {
			return nil, err
		}
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if err := staging.UnpackWithPolicy(ctx, file, "", s.policy); err != nil {
		return nil, err
	}
	return file, nil
}

func (s *jobStaging) close(
	ctx context.Context,
	client *agentclient.Client,
	claim agentproto.PollResponse,
) (result error) {
	defer func() { result = errors.Join(result, s.closeHandles()) }()
	if s.container != nil {
		result = s.container.Close(ctx)
	}
	if s.artifactContainer != nil {
		result = errors.Join(result, s.artifactContainer.Close(ctx))
	}
	if err := s.recordRoots(false); err != nil {
		return errors.Join(result, runner.ErrContainerCleanup, err)
	} else if s.container == nil {
		if err := persistHostStagingCleanup(
			client,
			claim,
			s.recoveryRoots,
		); err != nil {
			return errors.Join(result, runner.ErrContainerCleanup, err)
		}
	}
	// Open handles retain ownership when a script moves a directory.
	for _, root := range []*os.File{s.scripts, s.workspace, s.artifactWorkspace, s.root} {
		if root == nil {
			continue
		}
		if err := purgeStagingHandle(root); err != nil {
			result = errors.Join(result, runner.ErrContainerCleanup, err)
		}
	}
	// Claims execute serially, so purge replacement trees before polling.
	if err := client.ResetStaging(); err != nil {
		result = errors.Join(result, runner.ErrContainerCleanup, err)
	}
	return result
}

func (s *jobStaging) closeHandles() error {
	var result error
	if s.input != nil {
		result = s.input.Close()
	}
	for _, root := range []*os.File{s.scripts, s.workspace, s.artifactWorkspace, s.root} {
		if root != nil {
			result = errors.Join(result, root.Close())
		}
	}
	return result
}
