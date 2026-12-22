package store

import (
	"cmp"
	"errors"
	"fmt"
	"maps"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

// modelInUse is a refused model deletion, MODEL_IN_USE: the deployments that
// name the model, and whether by may delete them all with it
// (Deleter.MayDeleteWith). errors.Is(err, ErrReferenced) holds.
func modelInUse(refs []DeploymentReference, by Deleter) *InUseError {
	return &InUseError{Code: messages.ErrorModelInUse, Referrers: []ReferrerGroup{deploymentReferrers(refs, &by)},
		Fallback: "The model is referenced by a deployment. Delete the related deployments first.", Err: ErrReferenced}
}

// modelReferences lists, per model in ids, the deployments that name it in
// tx, with each one's instance rows counted: three queries, however many
// models and deployments there are.
func modelReferences(tx *gorm.DB, ids []uint) (map[uint][]DeploymentReference, error) {
	refs, err := deploymentReferences(tx, func(q *gorm.DB) *gorm.DB { return q.Where("model_id IN ?", ids) }, nil)
	if err != nil || len(refs) == 0 {
		return nil, err
	}
	var owners []Deployment
	if err := acrossTenants(tx).db.Select("ID", "ModelID").Where("model_id IN ?", ids).Find(&owners).Error; err != nil {
		return nil, err
	}
	modelOf := make(map[uint]uint, len(owners))
	for _, dep := range owners {
		modelOf[dep.ID] = dep.ModelID
	}
	out := make(map[uint][]DeploymentReference, len(ids))
	for _, ref := range refs {
		out[modelOf[ref.ID]] = append(out[modelOf[ref.ID]], ref)
	}
	return out, nil
}

// ModelDeletion is one model's outcome in DeleteModels.
type ModelDeletion struct {
	ID uint
	// Name is the model's name, its source id when it has none; empty when
	// the model was not there.
	Name string
	// Deployments are the stopped deployments deleted together with it.
	Deployments []DeploymentReference
	// Err is why the model is still there, nil when it was deleted:
	// ErrNotFound (no such model, deleted already), a MODEL_IN_USE *InUseError,
	// ErrCacheDeletionPending (a node has not confirmed a cache deletion) or
	// ErrStateChanged (a deployment it named went while it was deleted).
	Err error
}

// DeleteModel removes an unused model and its derived node/profile rows. A
// deployment keeps the model definition authoritative, even after it stops:
// a model any deployment of any tenant names is refused with
// MODEL_IN_USE (modelInUse) listing them. With withIdleDeployments the
// deployments go too, in the same transaction, when by may delete them with
// it (Deleter.MayDeleteWith: every one stopped with no instance row left,
// and in by's tenant unless by is a platform administrator); any other
// still refuses the whole deletion (GWKS-530, ADR 0099 decision 7). It
// returns the deployments it deleted. It is DeleteModels with one model, and
// answers that model's refusal as its error.
func (s *Store) DeleteModel(id uint, withIdleDeployments bool, by Deleter) ([]DeploymentReference, error) {
	out, err := s.DeleteModels([]uint{id}, withIdleDeployments, by)
	if err != nil {
		return nil, err
	}
	return out[0].Deployments, out[0].Err
}

// DeleteModels deletes each model in ids as DeleteModel does one, in one
// write transaction (docs/dev/batch-operations.md): what decides each model
// is read once for all of them (IN), the deletable ones are deleted together
// a statement per table, and one that changed meanwhile rolls back alone
// under its own savepoint, leaving the others deleted.
// The outcomes are one per distinct id, in ascending id order; a refused
// model's reason is its Err, checked in DeleteModel's order: gone, named by
// deployments, a cache deletion not yet confirmed. The error is the
// transaction's own failure, after which nothing was deleted. Changes are
// published after the commit, one per deleted object.
//
// The rule on who may delete the deployments with a model is decided here,
// in the transaction that deletes them, so a deployment another tenant
// makes after a caller's read ahead is never deleted by it.
func (s *Store) DeleteModels(ids []uint, withIdleDeployments bool, by Deleter) ([]ModelDeletion, error) {
	ids = sortedUnique(ids)
	var out []ModelDeletion
	var gone map[uint]deletedDeployment
	err := s.db.Transaction(func(tx *gorm.DB) error {
		out, gone = make([]ModelDeletion, len(ids)), map[uint]deletedDeployment{}
		if len(ids) == 0 {
			return nil
		}
		var models []Model
		if err := tx.Select("ID", "Name", "SourceID").Where("id IN ?", ids).Find(&models).Error; err != nil {
			return err
		}
		names := make(map[uint]string, len(models))
		for _, m := range models {
			names[m.ID] = cmp.Or(m.Name, m.SourceID, fmt.Sprintf("#%d", m.ID))
		}
		refs, err := modelReferences(tx, ids)
		if err != nil {
			return err
		}
		// An unconfirmed cache deletion must outlive the rows it is about
		// (checkNoCacheDeletion): removing them would let a replacement race
		// its remote RPC.
		var pendingIDs []uint
		if err := tx.Model(&ModelFile{}).Distinct("model_id").Where("model_id IN ? AND state = ?", ids, proto.MFDeleting).Pluck("model_id", &pendingIDs).Error; err != nil {
			return err
		}
		pending := s.modelFiles.deletingModels(0)
		for _, id := range pendingIDs {
			pending[id] = true
		}
		var eligible []int
		for i, id := range ids {
			out[i] = ModelDeletion{ID: id, Name: names[id]}
			switch {
			case out[i].Name == "":
				out[i].Err = ErrNotFound
			case len(refs[id]) > 0 && (!withIdleDeployments || !by.MayDeleteWith(refs[id])):
				out[i].Err = modelInUse(refs[id], by)
			case pending[id]:
				out[i].Err = ErrCacheDeletionPending
			default:
				eligible = append(eligible, i)
			}
		}
		// All the deletable models go together under one savepoint, a
		// statement per table. Only when one of them is not as read does
		// that savepoint roll back, and each model is then deleted under
		// its own, so the one that changed leaves the others deleted.
		together := make([]uint, len(eligible))
		for n, i := range eligible {
			together[n] = ids[i]
		}
		rows, err := deleteModelsSavepoint(tx, together, refs)
		if err == nil {
			for _, i := range eligible {
				out[i].Deployments = refs[ids[i]]
			}
			gone = rows
			return nil
		}
		if !itemRefusal(err) {
			return err
		}
		for _, i := range eligible {
			id := ids[i]
			rows, err := deleteModelsSavepoint(tx, []uint{id}, refs)
			switch {
			case err == nil:
				out[i].Deployments = refs[id]
				maps.Copy(gone, rows)
			case itemRefusal(err):
				out[i].Err = err
			default:
				return err
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for depID, rows := range gone {
		s.publishDeletedDeployment(depID, rows)
	}
	for _, o := range out {
		if o.Err == nil {
			s.Bus.PublishChange("model", uintKey(o.ID), "deleted")
		}
	}
	return out, nil
}

// itemRefusal reports whether err is one model's own outcome in
// DeleteModels rather than the transaction's failure.
func itemRefusal(err error) bool {
	return errors.Is(err, ErrNotFound) || errors.Is(err, ErrStateChanged)
}

// deleteModelsSavepoint is deleteModelsTx under a savepoint of tx, which
// rolls back when it fails.
func deleteModelsSavepoint(tx *gorm.DB, ids []uint, refs map[uint][]DeploymentReference) (map[uint]deletedDeployment, error) {
	var rows map[uint]deletedDeployment
	err := tx.Transaction(func(sp *gorm.DB) error {
		var err error
		rows, err = deleteModelsTx(sp, ids, refs)
		return err
	})
	return rows, err
}

// deleteModelsTx removes the models ids, the idle deployments refs lists for
// them, and their file and profile rows in tx, one statement per table
// however many models there are. It fails with ErrStateChanged when one of
// those deployments is gone and with ErrNotFound when one of the models is;
// what it wrote is then the caller's to roll back.
func deleteModelsTx(tx *gorm.DB, ids []uint, refs map[uint][]DeploymentReference) (map[uint]deletedDeployment, error) {
	if len(ids) == 0 {
		return map[uint]deletedDeployment{}, nil
	}
	var deps []uint
	for _, id := range ids {
		for _, ref := range refs[id] {
			deps = append(deps, ref.ID)
		}
	}
	gone, err := deleteDeploymentsTx(tx, deps)
	if errors.Is(err, ErrNotFound) {
		// Somebody deleted one since it was listed: its model is still
		// there, so this is a changed state, not a missing model.
		return nil, ErrStateChanged
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Where("model_id IN ?", ids).Delete(&ModelFile{}).Error; err != nil {
		return nil, err
	}
	if err := tx.Where("model_id IN ?", ids).Delete(&Profile{}).Error; err != nil {
		return nil, err
	}
	result := tx.Where("id IN ?", ids).Delete(&Model{})
	if result.Error != nil {
		return nil, result.Error
	}
	if result.RowsAffected != int64(len(ids)) {
		return nil, ErrNotFound
	}
	return gone, nil
}
