package controller

import (
	"encoding/json"
	"slices"

	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// A unit node replacement moved back to its returning node is recovered
// there only while it would start as the undoing left it (ADR 0070, decision
// 8): the deployment not stopped since, and nothing it starts with edited.
// What it starts with is derived from the deployment's row; nothing is
// stored for it. The row is also written for what does not change how the
// unit starts - another unit moved or moved back, a sleep order, the routing
// policy, the health check - and those writes leave the recovery as it is.
//
// A stop counts once the controller has acted on it: the pass that tears the
// deployment down drops the undoing (nodeFailover.forgetStopped), as it
// removes the failed rows a failed replica would be recovered from. A stop
// and a start that both land before that pass stopped nothing that ran.

// returnedLaunch is what a returned unit starts with, as the deployment's row
// says: the row's launch columns, the placement's shape (everything but the
// units, which are counted), and the unit itself, its nodes and cards.
type returnedLaunch struct {
	columns launchColumns
	shape   string
	unit    planning.PDUnit
}

// launchColumns are the columns of a deployment's row a launch of one of its
// units reads, store.Deployment's field names. Every other column is named in
// notLaunchColumns, with the reason; a test keeps the two lists complete.
type launchColumns struct {
	State                    store.DeploymentState
	ModelID                  uint
	TemplateID               uint
	TemplateSpecSource       string
	TemplateSpecName         string
	TemplateScenario         string
	CatalogSelectionSnapshot string
	ServedName               string
	SaveToStorageID          uint
	Engine                   string
	Image                    string
	QuickParams              string
	ExtraArgs                string
	Env                      string
	ContainerOverrides       string
	Replicas                 int
	CPULimitMillis           int64
	MemoryLimitBytes         int64
	VRAMLimitBytes           int64
	PartitionBackend         string
	SMLimitPct               int
	Sleepable                bool
	DistGroup                string
	DistRole                 string
	NNodes                   int
	NodeRank                 int
	MasterPort               int
	UnitsAuto                bool
	StartTimeoutSec          int
	PriorityScheduling       bool
	YieldPolicy              string
	IdleSec                  int
	SleepLevelPref           string
	MaxServeSec              int
	Unfinished               string
	UnfinishedWaitSec        int
	HoldMaxSec               int
}

// notLaunchColumns are the columns of a deployment's row that do not change
// how a unit moved back starts, by field name.
var notLaunchColumns = map[string]string{
	"ID":                      "identity",
	"TenantID":                "ownership, which never changes (ADR 0099 decision 2)",
	"OwnerAccountID":          "who a count limit and metering charge it to, not what a unit launches",
	"Name":                    "display name",
	"TemplateDeviated":        "says whether the configuration differs from its template; the configuration itself is compared",
	"NodeID":                  "derived from the placement, which another unit's move rewrites",
	"NodeIDs":                 "derived from the placement, which another unit's move rewrites",
	"Placement":               "compared as its shape and the unit's own ranks and cards (placementShape)",
	"MasterAddr":              "the first unit's resolved leader address, cleared when that leader moves",
	"RoutingPolicy":           "the gateway's routing",
	"HealthCheck":             "the server's health check, which only reports",
	"HealthCheckThresholdSec": "the server's health check, which only reports",
	"TokenizeDisabled":        "the gateway's tokenize routes",
	"DesiredSleep":            "a sleep order, which a running replica follows",
	"PlacementStrategy":       "orders the candidate pool; a named unit names its nodes",
	"NodeReplaceAfterSec":     "when a lost node's ranks move, not how a unit starts",
	"RestartRequestedAt":      "a rolling restart's progress",
	"GeneratedTaskArgs":       "editing provenance only; ExtraArgs already includes the full launch arguments",
	"LaunchConfigChangedAt":   "when the configuration last changed; the configuration itself is compared",
	"CreatedAt":               "bookkeeping",
	"UpdatedAt":               "bookkeeping: every write moves it",
}

func launchColumnsOf(dep *store.Deployment) launchColumns {
	return launchColumns{
		State: dep.State, ModelID: dep.ModelID, TemplateID: dep.TemplateID,
		TemplateSpecSource: dep.TemplateSpecSource, TemplateSpecName: dep.TemplateSpecName, TemplateScenario: dep.TemplateScenario,
		CatalogSelectionSnapshot: dep.CatalogSelectionSnapshot, ServedName: dep.ServedName, SaveToStorageID: dep.SaveToStorageID,
		Engine: dep.Engine, Image: dep.Image, QuickParams: dep.QuickParams, ExtraArgs: dep.ExtraArgs, Env: dep.Env,
		ContainerOverrides: dep.ContainerOverrides, Replicas: dep.Replicas,
		CPULimitMillis: dep.CPULimitMillis, MemoryLimitBytes: dep.MemoryLimitBytes,
		VRAMLimitBytes: dep.VRAMLimitBytes, PartitionBackend: dep.PartitionBackend, SMLimitPct: dep.SMLimitPct, Sleepable: dep.Sleepable,
		DistGroup: dep.DistGroup, DistRole: dep.DistRole, NNodes: dep.NNodes, NodeRank: dep.NodeRank, MasterPort: dep.MasterPort,
		UnitsAuto: dep.UnitsAuto, StartTimeoutSec: dep.StartTimeoutSec, PriorityScheduling: dep.PriorityScheduling,
		YieldPolicy: dep.YieldPolicy, IdleSec: dep.IdleSec, SleepLevelPref: dep.SleepLevelPref, MaxServeSec: dep.MaxServeSec,
		Unfinished: dep.Unfinished, UnfinishedWaitSec: dep.UnfinishedWaitSec, HoldMaxSec: dep.HoldMaxSec,
	}
}

// placementShape is the placement document with every list of units
// replaced by its length: the cards, the degrees, the PD mode and policies,
// and how many units each role has, but not which nodes the units are on,
// which a move of another unit rewrites. ok is false for a placement that
// cannot be read.
func placementShape(stored string) (string, bool) {
	if stored == "" || stored == "null" {
		return "", true
	}
	var document map[string]any
	if json.Unmarshal([]byte(stored), &document) != nil {
		return "", false
	}
	countUnits(document)
	if pd, ok := document["pd"].(map[string]any); ok {
		if roles, ok := pd["roles"].(map[string]any); ok {
			for _, role := range roles {
				if role, ok := role.(map[string]any); ok {
					countUnits(role)
				}
			}
		}
	}
	encoded, err := json.Marshal(document) // map keys in order: one text per shape
	if err != nil {
		return "", false
	}
	return string(encoded), true
}

func countUnits(object map[string]any) {
	if units, ok := object["units"].([]any); ok {
		object["units"] = len(units)
	}
}

// returnedLaunchOf is what the unit starts with by the row dep; nil when its
// placement cannot be read, which no later row matches.
func returnedLaunchOf(dep *store.Deployment, unit planning.PDUnit) *returnedLaunch {
	shape, ok := placementShape(dep.Placement)
	if !ok {
		return nil
	}
	return &returnedLaunch{columns: launchColumnsOf(dep), shape: shape, unit: unit}
}

// startsAsBefore reports whether the unit would start as launch says: the
// row dep as before (rowAsBefore), and the unit, as that row has it, with the
// same nodes and cards on every rank.
func (launch *returnedLaunch) startsAsBefore(dep *store.Deployment, unit planning.PDUnit) bool {
	return launch.rowAsBefore(dep) && sameRanksAndCards(unit, launch.unit)
}

// rowAsBefore reports whether the row dep has the launch columns and the
// placement shape launch has.
func (launch *returnedLaunch) rowAsBefore(dep *store.Deployment) bool {
	if launch == nil || launchColumnsOf(dep) != launch.columns {
		return false
	}
	shape, ok := placementShape(dep.Placement)
	return ok && shape == launch.shape
}

// sameRanksAndCards reports whether two units have the same node and the same
// pinned cards on every rank.
func sameRanksAndCards(a, b planning.PDUnit) bool {
	ra, rb := a.Ranks(), b.Ranks()
	if len(ra) != len(rb) {
		return false
	}
	for i := range ra {
		if ra[i].NodeUUID != rb[i].NodeUUID || !slices.Equal(ra[i].GPUIndexes, rb[i].GPUIndexes) {
			return false
		}
	}
	return true
}
