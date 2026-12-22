package deployment

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/deploy"
	"gpuworks.ai/gpuworks/internal/server/imagecatalog"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/planning"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// materializeDeployRequest builds the launch configuration shared by the
// estimator, command preview and stored deployment. For a new deployment
// without a template, the command and stored launch include task defaults
// derived for the current image. The editable extra_args field omits those
// defaults so the next image can select its own task.
// engineVersion comes from requestEngineVersion and rules out defaults
// for flags the selected image may reject.
func materializeDeployRequest(engine string, req *dto.DeployRequest, selection templateSelection, cards []deploy.CardFacts, engineVersion string) (deploy.Materialized, error) {
	return materializeDeployRequestWithBase(engine, req, selection, cards, engineVersion, nil)
}

// An edit's complete draft includes unchanged stored fields. Base keeps those
// below newly stated extra_args, and only the changed fields are validated as
// new choices, just as in editedDeployment.
func materializeDeployRequestWithBase(engine string, req *dto.DeployRequest, selection templateSelection, cards []deploy.CardFacts, engineVersion string, base *editLaunchBase) (deploy.Materialized, error) {
	if err := ValidateRequestContainerOverrides(req.ContainerOverrides, ""); err != nil {
		return deploy.Materialized{}, err
	}
	var quickBase *deploy.LaunchConfig
	var stored *deploy.StoredLaunchConfig
	if base != nil {
		quickBase, stored = &base.Quick, &base.Args
	}
	extra, err := deploy.ParseArgsText(req.ExtraArgs)
	if err != nil {
		return deploy.Materialized{}, wrapProductError(messages.ErrorExtraArgsInvalid, "extra_args cannot be parsed", deploy.ArgvTextParams(err), err)
	}
	if err := deploy.ValidateExtraArgsJSON(extra); err != nil {
		return deploy.Materialized{}, err
	}
	command, err := effectiveRequestCommand(req, selection)
	if err != nil {
		return deploy.Materialized{}, err
	}
	if err := ValidateChangedExtraArgs(engine, extra, command, stored); err != nil {
		return deploy.Materialized{}, err
	}
	templateArgs := selection.ExtraArgs
	// Task intent comes from the current explicit API contract, never a model
	// name or an architecture guess. A full command/entrypoint remains owned
	// by its author; only the ordinary engine-generated command gets defaults.
	cmdDisplay, _ := req.ContainerOverrides["cmd_display"].(string)
	if command.InterpretEngineDialect && len(command.Entrypoint) == 0 && strings.TrimSpace(cmdDisplay) == "" {
		defaults := deploy.PoolingTaskArgs(engine, engineVersion, selection.APIContract, templateArgs, extra)
		if selection.Spec != nil {
			templateArgs = append(append([]string(nil), templateArgs...), defaults...)
		} else {
			// Raw-model deployments have no catalog snapshot: keep the derived
			// tokens in their existing persisted extra_args launch column.
			extra = append(extra, defaults...)
		}
	}
	out, err := deploy.Materialize(deploy.MaterializeInput{
		Engine: engine, Command: &command, Raw: req.QuickParams, Unset: req.QuickParamsUnset, NoInherit: req.QuickParamsNoInherit, TemplateArgs: templateArgs, ExtraArgs: extra, Cards: cards,
		EngineVersion: engineVersion, Base: quickBase,
	})
	if err != nil {
		return deploy.Materialized{}, err
	}
	if quickBase == nil {
		err = validateRequestedLaunchConfig(engine, req, extra)
	} else {
		err = ValidateEditedLaunchConfig(engine, req, extra, *quickBase, out.Quick)
	}
	if err != nil {
		return deploy.Materialized{}, err
	}
	return out, nil
}

// ValidateChangedExtraArgs applies the target dictionary to new user tokens.
// Create, evaluate and edit share the same historical and manual allowances.
func ValidateChangedExtraArgs(engine string, args []string, command deploy.EffectiveCommand, stored *deploy.StoredLaunchConfig) error {
	if !command.InterpretEngineDialect || sameStoredExtraArgs(engine, args, stored) {
		return nil
	}
	return deploy.ValidateExtraArgsForEngine(engine, args)
}

func sameStoredExtraArgs(engine string, args []string, stored *deploy.StoredLaunchConfig) bool {
	if stored == nil {
		return false
	}
	previousEngine, err := deploy.SelectEngine(stored.Engine)
	if err != nil || previousEngine.Name() != engine {
		return false
	}
	previous, err := deploy.ParseArgsText(stored.ExtraArgsText)
	return err == nil && slices.Equal(previous, args)
}

func effectiveRequestCommand(req *dto.DeployRequest, selection templateSelection) (deploy.EffectiveCommand, error) {
	overrides, err := RequestContainerOverrides(req.ContainerOverrides)
	if err != nil {
		return deploy.EffectiveCommand{}, err
	}
	return deploy.ResolveEffectiveCommand(overrides, selection.Entrypoint)
}

// validateRequestedLaunchConfig checks what this request stated - its form
// fields and its extra_args, including the values lifted out of them - against
// the parameter dictionary and the cross-field rules.
//
// A catalog spec's own arguments are deliberately not held to those rules. They
// are a curated artifact whose author writes the upstream recipe verbatim (GLM
// 4.5V's `--allowed-local-media-path /` is the upstream recipe and the form's
// rule forbids it), and the server has always passed them through. ADR 0020
// gives catalog packages their own import-time check, which is where a spec the
// dictionary cannot decode is rejected; making a curated recipe fail at deploy
// time would only move that report to the worst possible moment.
func validateRequestedLaunchConfig(engine string, req *dto.DeployRequest, extra []string) error {
	stated, err := deploy.Materialize(deploy.MaterializeInput{Engine: engine, Raw: req.QuickParams, Unset: req.QuickParamsUnset, NoInherit: req.QuickParamsNoInherit, ExtraArgs: extra})
	if err != nil {
		return err
	}
	if err := deploy.ValidateLaunchConfigForEngine(engine, stated.Quick); err != nil {
		return fmt.Errorf("invalid quick_params: %w", err)
	}
	return nil
}

// ValidateEditedLaunchConfig is shared by edit evaluation and save. New
// values are checked separately from the dependencies of the effective edit.
func ValidateEditedLaunchConfig(engine string, req *dto.DeployRequest, extra []string, before, effective deploy.LaunchConfig) error {
	edited, removed, err := deploy.EditedParams(engine, before, req.QuickParams, req.QuickParamsUnset)
	if err != nil {
		return err
	}
	// removed holds only keys cleared from before; keys owned by a composite
	// flag in extra_args were already validated against before in the primary
	// Materialize call so a single-edit migration from quick_params to
	// extra_args does not trip an unset conflict on Base=nil.
	if shared, err := deploy.SharedFlagParamKeys(engine, extra); err == nil && len(shared) > 0 && len(removed) > 0 {
		filtered := make([]string, 0, len(removed))
		for _, key := range removed {
			if !slices.Contains(shared, key) {
				filtered = append(filtered, key)
			}
		}
		removed = filtered
	}
	stated, err := deploy.Materialize(deploy.MaterializeInput{Engine: engine, Raw: edited, Unset: removed, NoInherit: req.QuickParamsNoInherit, ExtraArgs: extra})
	if err != nil {
		return err
	}
	if err := deploy.ValidateEditedLaunchConfig(engine, stated.Quick, before, effective); err != nil {
		return fmt.Errorf("invalid quick_params: %w", err)
	}
	return nil
}

// launchConfigMap renders a launch configuration as the object clients read and
// the deployment row stores. Going through the configuration's own JSON keeps
// the wire keys and the stored column identical by construction.
func launchConfigMap(quick deploy.LaunchConfig) map[string]any {
	encoded, err := json.Marshal(quick)
	if err != nil {
		return nil
	}
	values := map[string]any{}
	if err := json.Unmarshal(encoded, &values); err != nil {
		return nil
	}
	return values
}

func LaunchConfigJSON(quick deploy.LaunchConfig) string {
	encoded, err := json.Marshal(quick)
	if err != nil {
		return ""
	}
	return string(encoded)
}

// catalogSelectionDocument renders the stored form of the selection a create
// request made. Where its model and image come from is not part of it: each
// node decides that when it starts.
func catalogSelectionDocument(selection templateSelection, image string) (string, error) {
	snapshot := snapshotTemplateSelection(selection, image)
	encoded, err := snapshot.Encode()
	if err != nil {
		return "", err
	}
	return string(encoded), nil
}

// flatTemplateRequestDiff reports which parts of a request depart from the
// catalog spec it selected. Parameters are compared as configurations rather
// than as argument text: the same value can be written as a form field or as a
// spec argument, and a deployment that says exactly what its template says has
// not deviated no matter which spelling it used.
func flatTemplateRequestDiff(requestedEngine, requestedScenario, requestedImage, requestedSpec string, req *dto.DeployRequest, selection templateSelection) []string {
	var diff []string
	if requestedEngine != "" && !strings.EqualFold(requestedEngine, selection.Spec.Engine) {
		diff = append(diff, "engine")
	}
	if requestedScenario != "" && !strings.EqualFold(requestedScenario, selection.Spec.Scenario) {
		diff = append(diff, "scenario")
	}
	if requestedImage != "" && !templateOwnsImage(selection, requestedImage) {
		diff = append(diff, "image")
	}
	if requestedSpec != "" && requestedSpec != selection.Spec.Name {
		diff = append(diff, "spec")
	}
	if supplied, ok := req.ContainerOverrides["env"]; ok {
		var requestedEnv map[string]string
		if raw, err := json.Marshal(supplied); err == nil {
			_ = json.Unmarshal(raw, &requestedEnv)
		}
		if !reflect.DeepEqual(requestedEnv, selection.Env) {
			diff = append(diff, "env")
		}
	}
	diff = append(diff, launchConfigDiff(req, selection)...)
	sort.Strings(diff)
	return diff
}

// launchConfigDiff compares the request's launch configuration against the one
// the template alone produces. A failure to materialize is itself a deviation
// worth reporting: the request is about to be rejected, and claiming it matches
// the template would be the one answer that is certainly wrong.
func launchConfigDiff(req *dto.DeployRequest, selection templateSelection) []string {
	engine := selection.Spec.Engine
	// Both sides run the template's image as far as the question goes: a
	// request that picked another image already reports "image".
	engineVersion := deploy.ImageEngineVersion(engine, selection.Spec.Image, "")
	// Neither side is given cards. The question here is whether the deployer
	// said something the template did not, and a default derived from the
	// card they target is not something they said - capping one side and not
	// the other would report every small card as a deviation.
	requested, err := materializeDeployRequest(engine, req, selection, nil, engineVersion)
	if err != nil {
		return []string{"params"}
	}
	templateCommand, commandErr := deploy.ResolveEffectiveCommand(deploy.ContainerOverrides{}, selection.Entrypoint)
	if commandErr != nil {
		return []string{"params"}
	}
	template, err := deploy.Materialize(deploy.MaterializeInput{Engine: engine, Command: &templateCommand, TemplateArgs: selection.ExtraArgs, EngineVersion: engineVersion})
	if err != nil {
		return []string{"params"}
	}
	var diff []string
	if LaunchConfigJSON(requested.Quick) != LaunchConfigJSON(template.Quick) {
		diff = append(diff, "params")
	}
	if len(requested.UserResidual) > 0 {
		diff = append(diff, "extra_args")
	}
	return diff
}

// imageEngineVersion is the engine release an image runs: what the image
// catalog records for it, otherwise what its tag says
// (deploy.ImageEngineVersion).
func (s *Service) imageEngineVersion(engine, image string) string {
	catalogVersion := ""
	if row, err := s.d.Store.ResolveImageRef(image); err == nil {
		catalogVersion = row.EngineVersion
	}
	return deploy.ImageEngineVersion(engine, image, catalogVersion)
}

// requestEngineVersion is the engine release a deploy request will run, as far
// as it can be told before placement: that of the image the request names,
// otherwise of the image catalog's pick for the node it targets, or for the
// vendor while it names no node - the resolution the preview and the create
// repeat once the node is chosen.
func (s *Service) requestEngineVersion(engine string, req *dto.DeployRequest, selection templateSelection, targetVendor string, node *store.Node) string {
	target := deploymentImageTarget(engine, targetVendor, node)
	target.Override = req.Image
	target.TrustedOverride = templateOwnsImage(selection, req.Image)
	return s.imageEngineVersion(engine, imagecatalog.Resolve(s.d.Store.ImageCatalogRepo(), target).Image)
}

// DeployTargetCards are the accelerators a request's card-dependent defaults
// have to fit: the cards it pinned, or every healthy card of the node it
// targets when it pinned none. An unhealthy card is left out because no
// deployment can land on one, and counting it would reserve against a card
// that will never run anything.
//
// Nothing is returned for a request with no node yet (the automatic mode
// decides one after submission), which leaves the dictionary's own defaults in
// place - the honest answer when the hardware is not known.
func DeployTargetCards(node *store.Node, placement any) []deploy.CardFacts {
	if node == nil {
		return nil
	}
	pinned, err := planning.ParsePlacement(placement)
	if err == nil && len(pinned.GPUIndexes) > 0 {
		cards := make([]deploy.CardFacts, 0, len(pinned.GPUIndexes))
		for _, index := range pinned.GPUIndexes {
			if gpu, ok := node.GPUByIndex(index); ok {
				cards = append(cards, deploy.CardFacts{Name: gpu.Name, MemoryTotalBytes: gpu.MemoryTotal})
			}
		}
		if len(cards) > 0 {
			return cards
		}
	}
	owned := node.OwnedGPUs()
	cards := make([]deploy.CardFacts, 0, len(owned))
	for _, gpu := range owned {
		if node.CardTakesWork(gpu) {
			cards = append(cards, deploy.CardFacts{Name: gpu.Name, MemoryTotalBytes: gpu.MemoryTotal})
		}
	}
	return cards
}

// editLaunchBase keeps the two edit allowances from the same stored row:
// unchanged fields yield to new arguments, and unchanged historical arguments
// retain their original engine's validation allowance. It lives for one request.
type editLaunchBase struct {
	Quick deploy.LaunchConfig
	Args  deploy.StoredLaunchConfig
	// Stored is the row the edit starts from, which the rules an edit judges
	// only when it changes their inputs compare against
	// (CheckEditPinnedParallelism, CheckEditSleepHostBacking).
	Stored *store.Deployment
}

// stored is the row an edit preview starts from; nil for a create preview.
func (b *editLaunchBase) stored() *store.Deployment {
	if b == nil {
		return nil
	}
	return b.Stored
}

// evaluationLaunchBase keeps deployment_id's historical missing-ID behavior:
// without a stored row this is a create preview. Real read/decoding failures
// cannot safely supply edit precedence and must reach the caller as errors.
func (s *Service) evaluationLaunchBase(id uint) (*editLaunchBase, error) {
	if id == 0 {
		return nil, nil
	}
	stored, err := s.d.Store.GetDeployment(id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	quick, err := StoredLaunchConfig(stored)
	if err != nil {
		return nil, err
	}
	return &editLaunchBase{Quick: quick, Args: deploy.StoredLaunchConfig{Engine: stored.Engine, ExtraArgsText: stored.ExtraArgs}, Stored: stored}, nil
}

// StoredLaunchConfig decodes the typed configuration used by both the edit
// draft and evaluation. Old rows without quick parameters remain valid.
func StoredLaunchConfig(dep *store.Deployment) (deploy.LaunchConfig, error) {
	var quick deploy.LaunchConfig
	if strings.TrimSpace(dep.QuickParams) == "" {
		return quick, nil
	}
	err := json.Unmarshal([]byte(dep.QuickParams), &quick)
	return quick, err
}

// requestTargetCards are the cards a request's defaults are measured against:
// DeployTargetCards, read as the partition a sleepable Ascend request runs in
// (deploy.SleepSliceCards). Evaluate and create both read them here, so the
// share a preview shows is the share a create stores.
func requestTargetCards(node *store.Node, req *dto.DeployRequest) []deploy.CardFacts {
	cards := DeployTargetCards(node, req.Placement)
	if node == nil {
		return cards
	}
	return deploy.SleepSliceCards(node.GPUVendor, req.Sleepable, requestVRAMLimitBytes(req), cards)
}
