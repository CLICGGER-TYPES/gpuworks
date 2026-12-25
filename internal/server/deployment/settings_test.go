package deployment

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
	"gpuworks.ai/gpuworks/internal/server/yieldpolicy"
)

var (
	_ SettingsReader = (*store.TenantStore)(nil)
	_ SettingsStore  = (*store.Store)(nil)
)

// settingsFake is deployment 7 of tenant 3, the instances of every tenant
// and what the store shares between tenants. It is both of the use cases'
// interfaces: a read of the tenant's answers only tenant 3's rows, and a row
// it does not hold is store.ErrNotFound where the store reports that.
// fail names the calls that fail; calls is every call after the lookup.
type settingsFake struct {
	dep     store.Deployment
	models  map[uint]store.Model
	insts   []store.Instance
	sharing []store.Deployment
	fail    map[string]error
	calls   []string
	asked   []uint // the deployments whose instances were read together

	beforeUnitsAuto func() // runs before the placement mode is written
}

func (f *settingsFake) Deployment(id uint) (*store.Deployment, error) {
	step := "lookup"
	if len(f.calls) > 0 {
		step = "reread"
		f.calls = append(f.calls, step)
	}
	if err := f.fail[step]; err != nil {
		return nil, err
	}
	if id != f.dep.ID {
		return nil, store.ErrNotFound
	}
	dep := f.dep
	return &dep, nil
}

func (f *settingsFake) step(name string) error {
	f.calls = append(f.calls, name)
	return f.fail[name]
}

func (f *settingsFake) instancesOf(ids ...uint) []store.Instance {
	var out []store.Instance
	for _, in := range f.insts {
		if in.TenantID == f.dep.TenantID && slices.Contains(ids, in.DeploymentID) {
			out = append(out, in)
		}
	}
	return out
}

func (f *settingsFake) InstancesForDeployment(depID uint) ([]store.Instance, error) {
	if err := f.step("instances"); err != nil {
		return nil, err
	}
	return f.instancesOf(depID), nil
}

func (f *settingsFake) InstancesForDeployments(ids []uint) ([]store.Instance, error) {
	f.asked = ids
	if err := f.step("neighbours"); err != nil {
		return nil, err
	}
	return f.instancesOf(ids...), nil
}

func (f *settingsFake) GetModel(id uint) (*store.Model, error) {
	if err := f.step("model"); err != nil {
		return nil, err
	}
	model, ok := f.models[id]
	if !ok {
		return nil, store.ErrNotFound
	}
	return &model, nil
}

func (f *settingsFake) SharingDeployments() ([]store.Deployment, error) {
	if err := f.step("sharing"); err != nil {
		return nil, err
	}
	return slices.Clone(f.sharing), nil
}

// write is a setter that does not report a missing deployment: like the
// store's, it changes nothing and succeeds.
func (f *settingsFake) write(id uint, set func(*store.Deployment)) error {
	if err := f.step("write"); err != nil {
		return err
	}
	if id == f.dep.ID {
		set(&f.dep)
	}
	return nil
}

// writeFound is a setter that reports a missing deployment.
func (f *settingsFake) writeFound(id uint, set func(*store.Deployment)) error {
	if err := f.write(id, set); err != nil {
		return err
	}
	if id != f.dep.ID {
		return store.ErrNotFound
	}
	return nil
}

func (f *settingsFake) SetDeploymentRoutingPolicy(id uint, policy string) error {
	return f.write(id, func(d *store.Deployment) { d.RoutingPolicy = policy })
}

func (f *settingsFake) SetDeploymentHealthCheck(id uint, enabled bool, thresholdSec int) error {
	return f.write(id, func(d *store.Deployment) { d.HealthCheck, d.HealthCheckThresholdSec = enabled, thresholdSec })
}

func (f *settingsFake) SetDeploymentTokenize(id uint, enabled bool) error {
	return f.write(id, func(d *store.Deployment) { d.TokenizeDisabled = !enabled })
}

func (f *settingsFake) SetDeploymentNodeReplaceAfter(id uint, afterSec int) error {
	return f.writeFound(id, func(d *store.Deployment) { d.NodeReplaceAfterSec = afterSec })
}

func (f *settingsFake) SetDeploymentYieldPolicy(id uint, p yieldpolicy.Policy) error {
	return f.writeFound(id, func(d *store.Deployment) { d.SetPolicy(p) })
}

func (f *settingsFake) SetDeploymentUnitsAuto(id uint, auto bool, from, placement string) error {
	if f.beforeUnitsAuto != nil {
		f.beforeUnitsAuto()
	}
	if placement != "" && f.dep.Placement != from {
		return store.ErrStateChanged
	}
	return f.writeFound(id, func(d *store.Deployment) {
		d.UnitsAuto = auto
		if placement != "" {
			d.Placement = placement
		}
	})
}

// newSettingsFake is a single-node deployment that can sleep, serving chat
// model 1; model 2 only generates images.
func newSettingsFake() *settingsFake {
	return &settingsFake{
		dep: store.Deployment{
			ID: 7, TenantID: 3, Name: "own", Engine: "vllm", Sleepable: true, NNodes: 1, ModelID: 1,
			RoutingPolicy: "failover", HealthCheckThresholdSec: 45, NodeReplaceAfterSec: 600, YieldPolicy: yieldpolicy.Never,
		},
		models: map[uint]store.Model{
			1: {ID: 1, Operations: `[{"type":"openai.chat","endpoint":"/v1/chat/completions"}]`},
			2: {ID: 2, Operations: `[{"type":"openai.image.generate","endpoint":"/v1/images/generations"}]`},
		},
		fail: map[string]error{},
	}
}

func (f *settingsFake) settings(t *testing.T) *Settings {
	t.Helper()
	settings, err := NewSettingChanges(f, f).Of(f.dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	return settings
}

// settingChange is one request to change a setting.
type settingChange func(*Settings) error

func routingChange(policy string) settingChange {
	return func(s *Settings) error { _, err := s.SetRoutingPolicy(policy); return err }
}

func healthChange(enabled bool, thresholdSec int) settingChange {
	return func(s *Settings) error {
		_, err := s.SetHealthCheck(dto.HealthCheckRequest{Enabled: enabled, ThresholdSec: thresholdSec})
		return err
	}
}

func tokenizeChange(enabled *bool) settingChange {
	return func(s *Settings) error { _, err := s.SetTokenize(dto.TokenizeRequest{Enabled: enabled}); return err }
}

func replacementChange(afterSec int) settingChange {
	return func(s *Settings) error { return s.SetNodeReplacement(dto.NodeReplacement{AfterSec: afterSec}) }
}

func yieldChange(req dto.YieldPolicyRequest) settingChange {
	return func(s *Settings) error { _, err := s.SetYieldPolicy(req); return err }
}

func modeChange(mode string) settingChange {
	return func(s *Settings) error {
		_, err := s.SetPlacementMode(dto.PlacementModeRequest{Mode: mode})
		return err
	}
}

// Every refusal is a wrong request with its code, text and params, and
// writes nothing. A change wrong in two ways is refused for the first.
func TestARefusedSettingWritesNothing(t *testing.T) {
	const (
		outOfRange  = "health_check_threshold_sec is out of range"
		uncheckable = "the model has no operation supported by health checks"
		replacement = "after_sec is 0 (never) or 60 to 604800"
		mode        = "mode is auto or manual"
		oneNode     = "a single-node deployment states its placement in its node requirements"
		notShared   = "only a single-node deployment shares its cards by yield policy"
	)
	threshold := func(got string) map[string]any {
		return map[string]any{"field": "health_check_threshold_sec", "detail": "health_check_threshold_sec must be between 1 and 600 seconds (got " + got + ")"}
	}
	noCheck := map[string]any{"field": "health_check", "detail": "health checks require chat, text completion, embeddings, reranking or System One decisions"}
	wait := map[string]any{"minimum": 60, "maximum": 604800}
	idle := dto.YieldPolicyRequest{Policy: "idle"}
	idleFor := func(sec int) dto.YieldPolicyRequest { return dto.YieldPolicyRequest{Policy: "idle", IdleSec: &sec} }
	idleRange := map[string]any{"field": "idle_sec", "reason": "out_of_range", "minimum": 15, "maximum": 604800}
	engine := map[string]any{"engine": "vllm"}

	for _, tc := range []struct {
		name   string
		edit   func(*settingsFake)
		change settingChange
		code   string
		text   string
		params map[string]any
		calls  []string
	}{
		{"unknown routing policy, named trimmed", nil, routingChange(" sideways "), messages.ErrorRoutingPolicyInvalid, "routing_policy is invalid", map[string]any{"routing_policy": "sideways"}, nil},
		{"threshold below", nil, healthChange(false, -1), messages.ErrorFieldInvalid, outOfRange, threshold("-1"), nil},
		{"threshold above", nil, healthChange(true, 601), messages.ErrorFieldInvalid, outOfRange, threshold("601"), nil},
		{"model without a checkable operation", func(f *settingsFake) { f.dep.ModelID = 2 }, healthChange(true, 30), messages.ErrorFieldInvalid, uncheckable, noCheck, []string{"model"}},
		{"unknown model", func(f *settingsFake) { f.dep.ModelID = 9 }, healthChange(true, 0), messages.ErrorFieldInvalid, uncheckable, noCheck, []string{"model"}},
		{"unreadable model", func(f *settingsFake) { f.fail["model"] = errors.New("disk I/O error") }, healthChange(true, 0), messages.ErrorFieldInvalid, uncheckable, noCheck, []string{"model"}},
		{"tokenize not stated", nil, tokenizeChange(nil), messages.ErrorFieldInvalid, "enabled is required", map[string]any{"field": "enabled", "detail": "enabled must be true or false"}, nil},
		{"replacement wait negative", nil, replacementChange(-60), messages.ErrorNodeReplacementInvalid, replacement, wait, nil},
		{"replacement wait below", nil, replacementChange(59), messages.ErrorNodeReplacementInvalid, replacement, wait, nil},
		{"replacement wait above", nil, replacementChange(604801), messages.ErrorNodeReplacementInvalid, replacement, wait, nil},
		{"no yield policy", nil, yieldChange(dto.YieldPolicyRequest{}), messages.ErrorYieldPolicyInvalid, "policy is required", map[string]any{"field": "policy", "reason": "required"}, nil},
		{"unknown yield policy", nil, yieldChange(dto.YieldPolicyRequest{Policy: "gold"}), messages.ErrorYieldPolicyInvalid, "policy is not a valid value", map[string]any{"field": "policy", "reason": "invalid_value"}, nil},
		{"idle time below", nil, yieldChange(idleFor(14)), messages.ErrorYieldPolicyInvalid, "idle_sec is 15 to 604800", idleRange, nil},
		{"idle time above", nil, yieldChange(idleFor(604801)), messages.ErrorYieldPolicyInvalid, "idle_sec is 15 to 604800", idleRange, nil},
		{"yield policy before sleep", func(f *settingsFake) { f.dep.Sleepable = false }, yieldChange(idleFor(14)), messages.ErrorYieldPolicyInvalid, "idle_sec is 15 to 604800", idleRange, nil},
		{"yield without sleep", func(f *settingsFake) { f.dep.Sleepable = false }, yieldChange(idle), messages.ErrorSleepNotEnabled, messages.SleepRefusalFallback(messages.ErrorSleepNotEnabled), engine, nil},
		{"yield without sleep, over several nodes", func(f *settingsFake) { f.dep.Sleepable, f.dep.NNodes = false, 2 }, yieldChange(idle), messages.ErrorSleepNotEnabled, messages.SleepRefusalFallback(messages.ErrorSleepNotEnabled), engine, nil},
		{"yield on an engine that cannot sleep", func(f *settingsFake) { f.dep.Engine = "no-such-engine" }, yieldChange(idle), messages.ErrorSleepEngineUnsupported, messages.SleepRefusalFallback(messages.ErrorSleepEngineUnsupported), map[string]any{"engine": "no-such-engine"}, nil},
		{"yield over several nodes", func(f *settingsFake) { f.dep.NNodes = 2 }, yieldChange(idle), messages.ErrorYieldPolicyShape, notShared, nil, nil},
		{"yield of a PD deployment", func(f *settingsFake) { f.dep.Placement = scheduleTestPD }, yieldChange(idle), messages.ErrorYieldPolicyShape, notShared, nil, nil},
		{"no placement mode", func(f *settingsFake) { f.dep.NNodes = 2 }, modeChange(""), messages.ErrorFieldInvalid, mode, map[string]any{"field": "mode"}, nil},
		{"unknown placement mode", func(f *settingsFake) { f.dep.NNodes = 2 }, modeChange("Auto"), messages.ErrorFieldInvalid, mode, map[string]any{"field": "mode"}, nil},
		{"placement mode before shape", nil, modeChange("sometimes"), messages.ErrorFieldInvalid, mode, map[string]any{"field": "mode"}, nil},
		{"one node to auto", nil, modeChange("auto"), messages.ErrorPlacementModeShape, oneNode, nil, nil},
		{"one node to manual", nil, modeChange("manual"), messages.ErrorPlacementModeShape, oneNode, nil, nil},
		{"one node with an unreadable placement", func(f *settingsFake) { f.dep.Placement = `{"pd":` }, modeChange("auto"), messages.ErrorPlacementModeShape, oneNode, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSettingsFake()
			if tc.edit != nil {
				tc.edit(f)
			}
			before := f.dep
			err := tc.change(f.settings(t))
			var product *messages.ProductError
			if KindOf(err) != KindInvalid || !errors.As(err, &product) {
				t.Fatalf("err = %v (kind %d), want a wrong request", err, KindOf(err))
			}
			if product.Code() != tc.code || err.Error() != tc.text || !reflect.DeepEqual(product.Params(), tc.params) {
				t.Fatalf("refused with %s %q %v, want %s %q %v", product.Code(), err, product.Params(), tc.code, tc.text, tc.params)
			}
			if !slices.Equal(f.calls, tc.calls) || !reflect.DeepEqual(f.dep, before) {
				t.Fatalf("calls = %v, want %v; stored %+v", f.calls, tc.calls, f.dep)
			}
		})
	}
}

// Any failure to read the deployment is that it does not exist, before the
// change is read.
func TestSettingsOfAMissingDeployment(t *testing.T) {
	f := newSettingsFake()
	if settings, err := NewSettingChanges(f, f).Of(99); settings != nil || KindOf(err) != KindNotFound || !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("missing = %v, %v (kind %d)", settings, err, KindOf(err))
	}
	boom := errors.New("disk I/O error")
	f.fail["lookup"] = boom
	if settings, err := NewSettingChanges(f, f).Of(7); settings != nil || KindOf(err) != KindNotFound || !errors.Is(err, boom) {
		t.Fatalf("unreadable = %v, %v (kind %d)", settings, err, KindOf(err))
	}
}

// A failure of a step is the server's own, a deployment deleted since the
// lookup included, where the store reports it, and ends the change there.
func TestSettingStepFailures(t *testing.T) {
	on := true
	severalNodes := func(f *settingsFake) { f.dep.NNodes = 2 }
	onACard := func(f *settingsFake) {
		f.insts = []store.Instance{settingsInstance(3, 7, 1, "[0]")}
	}
	idle := yieldChange(dto.YieldPolicyRequest{Policy: "idle"})
	for _, tc := range []struct {
		name   string
		edit   func(*settingsFake)
		change settingChange
		fail   string
		calls  []string
		gone   bool // the store reports a deployment that is gone at this step
	}{
		{"routing", nil, routingChange("failover"), "write", []string{"write"}, false},
		{"health check", nil, healthChange(true, 30), "write", []string{"model", "write"}, false},
		{"tokenize", nil, tokenizeChange(&on), "write", []string{"write"}, false},
		{"node replacement", nil, replacementChange(120), "write", []string{"write"}, true},
		{"yield policy", nil, idle, "write", []string{"write"}, true},
		{"its cards", onACard, idle, "instances", []string{"write", "instances"}, false},
		{"who shares", onACard, idle, "sharing", []string{"write", "instances", "sharing"}, false},
		{"their cards", onACard, idle, "neighbours", []string{"write", "instances", "sharing", "neighbours"}, false},
		{"placement mode", severalNodes, modeChange("auto"), "write", []string{"write"}, true},
		{"read after the placement mode", severalNodes, modeChange("auto"), "reread", []string{"write", "reread"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			causes := []error{errors.New("disk I/O error")}
			if tc.gone {
				causes = append(causes, store.ErrNotFound)
			}
			for _, cause := range causes {
				f := newSettingsFake()
				if tc.edit != nil {
					tc.edit(f)
				}
				f.fail[tc.fail] = cause
				if err := tc.change(f.settings(t)); err == nil || KindOf(err) != KindInternal || !errors.Is(err, cause) {
					t.Fatalf("err = %v (kind %d), want the server's own %v", err, KindOf(err), cause)
				}
				if !slices.Equal(f.calls, tc.calls) {
					t.Fatalf("calls = %v, want %v", f.calls, tc.calls)
				}
			}
		})
	}
}

func TestSetRoutingPolicy(t *testing.T) {
	for policy, want := range map[string]string{" prefix_affinity ": "prefix_affinity", "failover": "failover", "": "least_request", "  ": "least_request"} {
		f := newSettingsFake()
		dep, err := f.settings(t).SetRoutingPolicy(policy)
		if err != nil || dep.RoutingPolicy != want || f.dep.RoutingPolicy != want {
			t.Fatalf("%q answered %+v, %v and stored %q; want %q", policy, dep, err, f.dep.RoutingPolicy, want)
		}
	}
}

// Both ends of the threshold are accepted and 0 keeps the stored one. The
// model is read only to turn the check on.
func TestSetHealthCheck(t *testing.T) {
	for _, tc := range []struct {
		name    string
		modelID uint
		req     dto.HealthCheckRequest
		want    int
		calls   []string
	}{
		{"on, threshold kept", 1, dto.HealthCheckRequest{Enabled: true}, 45, []string{"model", "write"}},
		{"on, shortest", 1, dto.HealthCheckRequest{Enabled: true, ThresholdSec: 1}, 1, []string{"model", "write"}},
		{"on, longest", 1, dto.HealthCheckRequest{Enabled: true, ThresholdSec: 600}, 600, []string{"model", "write"}},
		{"off, threshold kept", 1, dto.HealthCheckRequest{}, 45, []string{"write"}},
		{"off with an unknown model", 9, dto.HealthCheckRequest{ThresholdSec: 20}, 20, []string{"write"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSettingsFake()
			f.dep.ModelID, f.dep.HealthCheck = tc.modelID, !tc.req.Enabled
			dep, err := f.settings(t).SetHealthCheck(tc.req)
			if err != nil {
				t.Fatal(err)
			}
			for _, got := range []store.Deployment{*dep, f.dep} {
				if got.HealthCheck != tc.req.Enabled || got.HealthCheckThresholdSec != tc.want {
					t.Fatalf("health check %v after %d s, want %v after %d s", got.HealthCheck, got.HealthCheckThresholdSec, tc.req.Enabled, tc.want)
				}
			}
			if !slices.Equal(f.calls, tc.calls) {
				t.Fatalf("calls = %v, want %v", f.calls, tc.calls)
			}
		})
	}
}

func TestSetTokenize(t *testing.T) {
	f := newSettingsFake()
	for _, enabled := range []bool{false, true} {
		dep, err := f.settings(t).SetTokenize(dto.TokenizeRequest{Enabled: &enabled})
		if err != nil || dep.TokenizeDisabled == enabled || f.dep.TokenizeDisabled == enabled {
			t.Fatalf("enabled %v answered %+v, %v and stored disabled %v", enabled, dep, err, f.dep.TokenizeDisabled)
		}
		f.calls = nil
	}
}

// 0 never moves a replica; otherwise both ends of the range are accepted.
func TestSetNodeReplacement(t *testing.T) {
	for _, afterSec := range []int{0, 60, 604800} {
		f := newSettingsFake()
		if err := f.settings(t).SetNodeReplacement(dto.NodeReplacement{AfterSec: afterSec}); err != nil || f.dep.NodeReplaceAfterSec != afterSec {
			t.Fatalf("%d s = %v, stored %d", afterSec, err, f.dep.NodeReplaceAfterSec)
		}
	}
}
