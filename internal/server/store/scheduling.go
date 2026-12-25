package store

import (
	"context"
	"errors"
	"time"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
)

// SchedulingTx exposes only the reads and writes used by a placement decision.
// Its private store routes every query (including reader()) to one transaction.
// Optional lookups retain their not-found semantics; other read errors poison
// the decision even when a legacy estimator uses a conservative fallback.
type SchedulingTx struct {
	store         *Store
	err           error
	created       []createdInstance
	updatedModels []uint
}

// createdInstance is an instance a placement decision created, and its
// deployment's tenant.
type createdInstance struct {
	uuid   string
	tenant TenantID
}

// schedulingTransactionTimeout bounds database work and lock ownership. The
// callback must honor cancellation and must not perform external I/O; a Go
// context cannot preempt arbitrary CPU work inside a callback.
const schedulingTransactionTimeout = 5 * time.Second

// WithSchedulingTx owns the outer transaction. The callback must be synchronous;
// its handle expires on return and must not be shared with another goroutine.
func (s *Store) WithSchedulingTx(ctx context.Context, fn func(*SchedulingTx) error) error {
	ctx, cancel := context.WithTimeout(ctx, schedulingTransactionTimeout)
	defer cancel()
	if err := s.rejectKnownRemoteSchedulingLeader(ctx); err != nil {
		// Another member leads scheduling: nothing was sent.
		return clusterAnswer(phaseBegin, err)
	}
	epoch, err := s.observedSchedulingGeneration(ctx)
	if err != nil {
		return err
	}
	var decision *SchedulingTx
	err = s.schedulingWriteTransaction(ctx, func(tx *gorm.DB) error {
		decision = &SchedulingTx{store: &Store{db: tx, readDB: tx, storeState: &storeState{audit: s.audit.bound(), secretbox: s.secretbox}}}
		if err := s.rejectStaleSchedulingEpoch(tx, epoch); err != nil {
			return err
		}
		if err := fn(decision); err != nil {
			return err
		}
		if decision.err != nil {
			return decision.err
		}
		return s.rejectStaleSchedulingEpoch(tx, epoch)
	})
	if err != nil {
		return err
	}
	if s.Bus != nil && decision != nil {
		for _, inst := range decision.created {
			if inst.uuid == "" {
				continue
			}
			_ = s.publishOwnedNotification(instanceNotifyKey(inst.uuid), inst.tenant)
		}
		for _, id := range decision.updatedModels {
			s.publishModelWeight(id)
		}
	}
	return nil
}

func instanceNotifyKey(uuid string) string {
	return "instance:" + uuid
}

func (t *SchedulingTx) check(err error) {
	if err != nil && !errors.Is(err, ErrNotFound) && !errors.Is(err, gorm.ErrRecordNotFound) && t.err == nil {
		t.err = err
	}
}

func (t *SchedulingTx) GetDeployment(id uint) (*Deployment, error) {
	v, e := t.store.GetDeployment(id)
	t.check(e)
	return v, e
}
func (t *SchedulingTx) NodeByID(id uint) (*Node, error) {
	v, e := t.store.NodeByID(id)
	t.check(e)
	return v, e
}
func (t *SchedulingTx) GetModel(id uint) (*Model, error) {
	v, e := t.store.GetModel(id)
	t.check(e)
	return v, e
}
func (t *SchedulingTx) InstancesForNode(id uint) ([]Instance, error) {
	v, e := t.store.InstancesForNode(id)
	t.check(e)
	return v, e
}
func (t *SchedulingTx) InstancesForDeployment(id uint) ([]Instance, error) {
	v, e := t.store.InstancesForDeployment(id)
	t.check(e)
	return v, e
}
func (t *SchedulingTx) ModelFileByModelNode(model, node uint) (*ModelFile, error) {
	v, e := t.store.ModelFileByModelNode(model, node)
	t.check(e)
	return v, e
}
func (t *SchedulingTx) ResolveImageRef(ref string) (*Image, error) {
	v, e := t.store.ResolveImageRef(ref)
	t.check(e)
	return v, e
}
func (t *SchedulingTx) ImageNode(image, node uint) (*ImageNode, error) {
	v, e := t.store.ImageNode(image, node)
	t.check(e)
	return v, e
}
func (t *SchedulingTx) FillModelWeight(id uint, weight int64) error {
	changed, e := fillModelWeight(t.store.db, id, weight)
	t.check(e)
	if e == nil && changed {
		t.updatedModels = append(t.updatedModels, id)
	}
	return e
}

// FillModelWeight records a catalog fact only while the stored value is unknown.
// A preview must not overwrite metadata which arrived after its initial read.
func (s *Store) FillModelWeight(id uint, weight int64) error {
	changed := false
	err := s.withBusinessWriteTx(context.Background(), func(tx *gorm.DB) error {
		var err error
		changed, err = fillModelWeight(tx, id, weight)
		return err
	})
	if err == nil && changed {
		s.publishModelWeight(id)
	}
	return err
}

func fillModelWeight(tx *gorm.DB, id uint, weight int64) (bool, error) {
	result := tx.Model(&Model{}).Where("id = ? AND weight_bytes <= 0", id).Update("weight_bytes", weight)
	if result.Error != nil || result.RowsAffected == 0 {
		return false, result.Error
	}
	if err := saveUnpublishedNotification(tx, CommittedNotification{
		RequestKey: modelNotifyKey(id), ResourceID: uintKey(id), Topic: "model", Reason: "weight_discovered",
	}); err != nil {
		return false, err
	}
	return true, nil
}

func (s *Store) publishModelWeight(id uint) {
	if s.Bus == nil {
		return
	}
	_ = s.publishCommittedNotification(modelNotifyKey(id))
}

func (t *SchedulingTx) GetSetting(key SettingKey) string {
	var setting Setting
	e := t.store.db.First(&setting, "key = ?", string(key)).Error
	t.check(e)
	return setting.Value
}
func (t *SchedulingTx) CreateInstance(i *Instance) error {
	if t.err != nil {
		return t.err
	}
	if i.State == "" {
		i.State = proto.InstPending
	}
	// The instance is written in its deployment's tenant, through that
	// tenant's handle (ADR 0099 decision 6).
	tenant, e := deploymentTenant(t.store.db, i.DeploymentID)
	if e != nil {
		t.err = e
		return e
	}
	i.TenantID = tenant
	if e := markTenant(t.store.db, tenant).Create(i).Error; e != nil {
		t.err = e
		return e
	}
	ev := instanceEventOf(t.store.db, i)
	e = addEventTo(t.store.db, tenant, &ev, "state", instanceEventCreated, map[string]any{"state": i.State})
	if e != nil {
		t.err = e
		return e
	}
	if i.UUID != "" {
		note := CommittedNotification{RequestKey: instanceNotifyKey(i.UUID), ResourceID: i.UUID, Topic: "instance", Reason: "created"}
		if e := t.store.db.Create(&note).Error; e != nil {
			t.err = e
			return e
		}
	}
	t.created = append(t.created, createdInstance{uuid: i.UUID, tenant: tenant})
	return nil
}
