package main

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"sync"
	"time"

	runner "github.com/DeveloperDurp/durpdeploy-agent/executor"
	"github.com/DeveloperDurp/durpdeploy-agent/internal/agentclient"
	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

// allow: SIZE_OK — claim states share heartbeat cancellation and recovery ownership.
func executeClaim(
	ctx context.Context,
	client *agentclient.Client,
	claim agentproto.PollResponse,
) error {
	if err := persistClaim(client, claim, claimLegacy); err != nil {
		return err
	}
	clearMarker := true
	defer func() {
		if clearMarker {
			if clearErr := clearClaim(client); clearErr != nil {
				slog.Error("remove claim marker", "err", clearErr)
			}
		}
	}()
	plaintext, err := client.DecodePayload(claim)
	if err != nil {
		return err
	}
	payload, err := decodePayloadWithResourcePolicy(plaintext, int64(claim.DeploymentID), client.ResourcePolicy())
	if err != nil {
		return err
	}
	if err := payload.validateExecution(client.SupportsStep); err != nil {
		return err
	}
	if container := client.ContainerExecutor(); container != nil {
		if err := container.CheckIdle(ctx); err != nil {
			return err
		}
	}
	slog.Info(
		"deployment received",
		"deployment_id", claim.DeploymentID,
		"steps", len(payload.Release.Steps),
	)
	if err := client.Start(
		ctx,
		claim.DeploymentID,
		claim.ClaimToken,
	); err != nil {
		return err
	}
	slog.Info("deployment started", "deployment_id", claim.DeploymentID)
	var hostSteps, containerSteps bool
	for _, step := range payload.Release.Steps {
		if step.ExecutionMode == agentproto.ExecutionContainer {
			containerSteps = true
		} else {
			hostSteps = true
		}
	}
	if containerSteps {
		if err := prepareContainerClaim(ctx, client, claim); err != nil {
			clearMarker = false
			return err
		}
	}
	executionCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	cancelled := false
	var cancelMu sync.Mutex
	logs := newLogSender(executionCtx, client, claim)
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		ticker := time.NewTicker(agentproto.HeartbeatInterval)
		defer ticker.Stop()
		for {
			select {
			case <-executionCtx.Done():
				return
			case <-ticker.C:
				response, heartbeatErr := client.Heartbeat(
					executionCtx,
					claim.DeploymentID,
					claim.ClaimToken,
				)
				if heartbeatErr != nil {
					cancel()
					return
				}
				if response.CancelRequested {
					cancelMu.Lock()
					cancelled = true
					cancelMu.Unlock()
					cancel()
					return
				}
			}
		}
	}()

	environment, secrets, err := payload.environment()
	var stage *jobStaging
	var output *os.File
	if err == nil && payload.Release.Staging {
		stage, err = newJobStaging(executionCtx, client, claim)
	}
	if err == nil {
		executor := newExecutor(client)
		scrubName := stepNameScrubber(client, secrets)
		config := runner.ExecutionConfig{
			DeploymentID: int64(claim.DeploymentID),
			Steps:        payload.Release.Steps,
			Environment:  environment,
			Secrets:      secrets,
			CallbacksForStep: func(step runner.Step) runner.Callbacks {
				name := scrubName(step.Name)
				slog.Info(
					"step started",
					"deployment_id", claim.DeploymentID,
					"step", name,
				)
				return runner.NewCallbacks(runner.CallbacksConfig{
					WriteLog: func(line string) error {
						slog.Info(
							"step output",
							"deployment_id", claim.DeploymentID,
							"step", name,
							"output", line,
						)
						return logs.Write(line)
					},
					Cancelled: func() bool {
						cancelMu.Lock()
						defer cancelMu.Unlock()
						return cancelled
					},
				})
			},
			StepFinished: func(step runner.Step, stepErr error) {
				status := agentproto.ResultSucceeded
				if stepErr != nil {
					status = agentproto.ResultFailed
				}
				slog.Info(
					"step finished",
					"deployment_id", claim.DeploymentID,
					"step", scrubName(step.Name),
					"status", status,
				)
			},
		}
		if stage != nil {
			err = stage.configure(
				executionCtx,
				client.ContainerExecutor(),
				&config,
			)
			if err == nil && payload.Release.Artifact != nil {
				err = stage.configureArtifact(executionCtx, client,
					claimedPackage{claim, *payload.Release.Artifact})
				if stage.artifactContainer != nil {
					config.ArtifactVolume = stage.artifactContainer.Volume
				} else {
					config.ArtifactDirectory = stage.artifactDirectory
				}
			}
		}
		if err == nil && hostSteps {
			if stage == nil {
				stage = &jobStaging{}
			}
			err = stage.prepareScripts(client, executor)
			if err == nil {
				if containerSteps {
					err = persistClaim(client, claim, claimCleanupPending, stage.recoveryRoots...)
				} else {
					err = persistHostStagingCleanup(client, claim, stage.recoveryRoots)
				}
			}
		}
		if err == nil {
			err = executor.ExecuteSteps(executionCtx, config)
		}
		if err == nil && payload.Release.Staging {
			output, err = stage.prepareOutput(executionCtx)
		}
	}
	// Only the verified, unlinked file is needed for upload. Keep the claim
	// alive until both the upload and all independent cleanup have finished.
	var upload chan error
	if output != nil {
		upload = make(chan error, 1)
		go func() {
			_, uploadErr := client.Staging(executionCtx, claim, output)
			upload <- errors.Join(uploadErr, output.Close())
		}()
	}
	flushed := make(chan error, 1)
	go func() { flushed <- logs.Flush(ctx) }()
	var runtimeRoots []*stagingRootRecord
	if stage != nil && errors.Is(err, runner.ErrHostProcessCleanup) {
		// A failed supervisor requires service-wide process cleanup on restart.
		err = errors.Join(
			err,
			stage.recordRoots(true),
			stage.closeHandles(),
		)
	} else if stage != nil && hostSteps && errors.Is(err, runner.ErrContainerCleanup) {
		// A container step in a mixed claim failed to confirm cleanup.
		err = errors.Join(err, stage.recordRoots(false), stage.closeHandles())
		runtimeRoots = stage.recoveryRoots
		stage = nil
	} else if stage != nil {
		err = errors.Join(
			err,
			stage.close(context.WithoutCancel(executionCtx), client, claim),
		)
	}
	if upload != nil {
		err = errors.Join(err, <-upload)
	}
	cancel()
	<-heartbeatDone
	if flushErr := <-flushed; flushErr != nil && err == nil {
		err = errors.Join(runner.ErrLogDelivery, flushErr)
	}
	wasCancelled := cancelled || errors.Is(err, runner.ErrCancelled) ||
		ctx.Err() != nil
	if errors.Is(err, runner.ErrContainerCleanup) {
		clearMarker = false
		if stage != nil && stage.container == nil {
			return errors.Join(err, persistHostStagingCleanup(client, claim, stage.recoveryRoots))
		}
		reportCtx, reportCancel := context.WithTimeout(
			context.WithoutCancel(ctx),
			agentproto.CancelAcknowledgementTimeout,
		)
		defer reportCancel()
		if reportErr := client.Result(
			reportCtx,
			claim.DeploymentID,
			agentproto.ResultRequest{
				ClaimToken: claim.ClaimToken,
				State:      agentproto.ResultCleanupUnconfirmed,
				Error:      "Container cleanup could not be confirmed. Restore runtime access; the agent will reconcile its owned attempts before polling.",
			},
		); reportErr != nil {
			return errors.Join(err, reportErr)
		}
		return errors.Join(
			err,
			persistClaim(client, claim, claimCleanupAcknowledged, runtimeRoots...),
		)
	}
	// Replace conservative cleanup state with the actual outcome before upload.
	// A failed upload must retain the claim authentication for restart recovery.
	clearMarker = false
	if wasCancelled {
		slog.Info(
			"deployment execution finished",
			"deployment_id", claim.DeploymentID,
			"status", "cancelled",
		)
		ackCtx, ackCancel := context.WithTimeout(
			context.WithoutCancel(ctx),
			agentproto.CancelAcknowledgementTimeout,
		)
		defer ackCancel()
		if persistErr := persistTerminalResult(
			client,
			claim,
			agentproto.CancelledRequest{
				ClaimToken: claim.ClaimToken,
			},
		); persistErr != nil {
			return persistErr
		}
		return resumeCleanupResult(ackCtx, client)
	}
	result := agentproto.ResultSucceeded
	if err != nil {
		result = agentproto.ResultFailed
	}
	slog.Info(
		"deployment execution finished",
		"deployment_id", claim.DeploymentID,
		"status", result,
	)
	if persistErr := persistTerminalResult(
		client,
		claim,
		agentproto.ResultRequest{
			ClaimToken: claim.ClaimToken, State: result,
			Error: resultDiagnostic(err),
		},
	); persistErr != nil {
		return errors.Join(err, persistErr)
	}
	return resumeCleanupResult(ctx, client)
}

func stepNameScrubber(client *agentclient.Client, secrets []string) func(string) string {
	settings, configured := client.StartupSettings()
	if !configured {
		return runner.NewScrubber(secrets).Scrub
	}
	scrubber, err := runner.NewScrubberWithPatterns(secrets, settings.ExtraScrubPatterns)
	if err != nil {
		// The start callback precedes the executor's rejection of invalid settings.
		return func(string) string { return "[REDACTED]" }
	}
	return scrubber.Scrub
}
