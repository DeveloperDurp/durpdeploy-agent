package main

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/DeveloperDurp/durpdeploy-agent/internal/agentclient"
	agentproto "github.com/DeveloperDurp/durpdeploy-agent/protocol"
)

type stagingRootRecord struct {
	Path   string `json:"path"`
	Device uint64 `json:"device"`
	Inode  uint64 `json:"inode"`
}

func persistHostStagingCleanup(
	client *agentclient.Client,
	claim agentproto.PollResponse,
	roots []*stagingRootRecord,
) error {
	sealed, err := client.SealTerminalReport(claim.DeploymentID,
		agentproto.ResultRequest{
			ClaimToken: claim.ClaimToken, State: agentproto.ResultFailed,
			Error: interruptedExecutionDiagnostic,
		})
	if err != nil {
		return err
	}
	marker := newClaimMarker(claim)
	marker.TerminalReport = sealed
	marker.HostStagingCleanup = true
	marker.HostStagingRoots = roots
	return writeClaimMarker(client, marker)
}

// Record the workspace separately before execution can move it outside its root.
// Before purge, the current parent can cover a nested workspace.
func (s *jobStaging) recordRoots(includeWorkspace bool) error {
	s.recoveryRoots = nil
	base := ""
	for _, root := range []*os.File{s.root, s.workspace, s.artifactWorkspace, s.scripts} {
		if root == nil {
			continue
		}
		record, err := captureStagingRoot(root)
		if err != nil {
			// An unavailable identity must block replay rather than skip cleanup.
			s.recoveryRoots = []*stagingRootRecord{{}}
			return err
		}
		if includeWorkspace && root == s.artifactWorkspace {
			if err := root.Chmod(0500); err != nil {
				return err
			}
		}
		if root == s.root {
			base = root.Name()
			if record != nil {
				base = record.Path
			}
		} else if record != nil {
			relative, err := filepath.Rel(base, record.Path)
			if !includeWorkspace && err == nil && relative != ".." &&
				!strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				continue // The staging root already owns this recovery obligation.
			}
		}
		if record != nil {
			if includeWorkspace && root != s.root {
				s.recoveryRoots = append(
					[]*stagingRootRecord{record},
					s.recoveryRoots...)
			} else {
				s.recoveryRoots = append(s.recoveryRoots, record)
			}
		}
	}
	return nil
}
