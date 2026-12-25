package app_test

import (
	"context"
	"io"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/app"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/enrollment"
	"gpuworks.ai/gpuworks/internal/server/selfinstall"
)

// The cluster commands are registered by a separately built server through
// cli.Options.Commands. This test names what they reach in every build, so
// renaming or removing one of these is a visible contract change; the engine
// functions that exist only in a clustered build are named in
// cluster_command_surface_dqlite_test.go.
func TestClusterCommandsReachTheInstallationSurface(t *testing.T) {
	var (
		_ func(string) (storagetier.Tier, error) = app.RecordedStorageTier
		_ app.ClusterCatchUp
		// A module of that server reads the cluster's state through its Host.
		_ func(*app.Host, context.Context, time.Duration) (app.ClusterObservation, error) = (*app.Host).ClusterObservation
		_                                                                                 = app.ClusterObservedMember{RaftProgress: &app.ClusterRaftProgress{State: app.ClusterRaftFollower}, RaftProgressUnknown: &app.ClusterRaftProgressUnknown{Reason: app.ClusterProgressRefused}}
		_                                                                                 = []app.ClusterProgressReason{app.ClusterProgressNotAsked, app.ClusterProgressNoTransport, app.ClusterProgressTimeout, app.ClusterProgressNoAnswer, app.ClusterProgressRefused, app.ClusterProgressUnusable}
		_                                                                                 = []app.ClusterRaftState{app.ClusterRaftUnavailable, app.ClusterRaftFollower, app.ClusterRaftCandidate, app.ClusterRaftLeader}
		_                                                                                 = app.ClusterShortfall{Kind: app.ClusterShortfallFewVoters}
		_                                                                                 = []app.ClusterShortfallKind{app.ClusterShortfallNone, app.ClusterShortfallVotersMissing}
		_                                                                                 = []app.ClusterFaultTolerance{app.ClusterTolerant, app.ClusterNotTolerant, app.ClusterToleranceUnverified}
		_ error                                                                           = app.ErrClusterObservationTimeout
		_                                                                                 = selfinstall.RenderUnit
		_                                                                                 = selfinstall.UnitConfig{}
		// A member's unit, the installer's handover wait and an upgrade's
		// stop-timeout drop-in all take the stop bound of the member's tier
		// (ADR 0112 decision 10; enterprise ADR 0055 decision 10).
		_ func(storagetier.Tier) time.Duration = app.MemberStopTimeout
		_                                      = selfinstall.UnitConfig{}.StopTimeout
		_ func(time.Duration) string           = selfinstall.StopTimeoutDropIn
		_                                      = selfinstall.NewIO
		_ *selfinstall.IO
		_ error = selfinstall.ErrNoTerminal
		// A cluster upgrade's precheck holds a target to this floor, not to
		// ConsoleUpgradeProtocol (docs/adr/0040 amendment 2026-12-09).
		_ int = selfinstall.ConsoleProtocolReplica
		_ int = selfinstall.ConsoleUpgradeProtocol
		// The backup commands read and prune archives in every build.
		_ func(string) (app.ClusterBackup, error)   = app.InspectClusterBackup
		_ func(string) ([]app.ClusterBackup, error) = app.ListClusterBackups
		_ func(string, int) ([]string, error)       = app.PruneClusterBackups
		_                                           = app.ClusterBackupManifest{}.Migrations
		_                                           = app.ClusterBackupManifest{}.MissingMaterials
		_                                           = app.ClusterBackupManifest{}.MissingObservability
		_                                           = app.ClusterBackupMissingMaterial{}
		_                                           = app.ClusterBackupMissingObservability{}
		_                                           = app.ClusterBackupOptions{}.Timeout
		_                                           = app.ClusterBackupOptions{}.ExcludeObservability
		_                                           = app.ClusterBackupOptions{}.ObservabilityMaxBytes
		_ int64                                     = app.DefaultClusterBackupObservabilityMaxBytes
		_                                           = app.ClusterRestoreOptions{}.ConfigFile
		_ error                                     = app.ErrClusterBackupInvalid
		_                                           = dto.ClusterInvitationResponse{}
		// Closed-member extension channel (ADR 0154).
		_ app.ClosedMemberAnswerer
		_ app.ClosedMemberStreamer
		_                                                                                                                     = app.ClusterPeerEndpoint{}
		_ func(context.Context, app.Config, string, string, string, []byte) ([]byte, error)                                   = app.AskClosedMember
		_ func(context.Context, app.Config, string, string, string, []byte, io.Writer) error                                  = app.StreamClosedMember
		_ func(context.Context, app.Config, string, string, string, time.Duration) (enrollment.ClusterUpgradeResponse, error) = app.ClusterUpgradeStepOnPeer
		_ func(context.Context, app.Config, time.Duration) ([]app.ClusterPeerEndpoint, error)                                 = app.DiscoverClusterPeers
		_ string                                                                                                              = enrollment.ClusterExtensionPrefix
		_ func(string) (string, bool, bool)                                                                                   = enrollment.ParseClusterExtensionPath
	)
	if selfinstall.ConsoleProtocolReplica > selfinstall.ConsoleUpgradeProtocol {
		t.Fatalf("the cluster floor %d is above the protocol this build answers, %d", selfinstall.ConsoleProtocolReplica, selfinstall.ConsoleUpgradeProtocol)
	}
	if selfinstall.DefaultDir == "" {
		t.Fatal("the default install directory is empty")
	}
	tier, err := app.RecordedStorageTier(t.TempDir())
	if err != nil || tier != storagetier.Standard {
		t.Fatalf("an installation that records no tier = %q, %v; want standard", tier, err)
	}
}
