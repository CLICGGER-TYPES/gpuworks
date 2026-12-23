package store

import (
	"context"
	"reflect"
	"slices"
	"sync"

	"gorm.io/gorm/schema"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/bus"
)

// instanceSchema is Instance's GORM schema, parsed once, to read a row's
// value by column name.
var instanceSchema = sync.OnceValues(func() (*schema.Schema, error) {
	return schema.Parse(&Instance{}, &sync.Map{}, schema.NamingStrategy{})
})

func (s *Store) updateInstanceStatus(inst *Instance, st proto.InstanceStatus) error {
	return s.applyInstanceStatus(inst, st, true)
}

// applyInstanceStatus (deploy.go) writes a status report to inst's row. With
// skipUnchanged, a report that changes nothing is not written
// (reportChangesNothing); without, every report is, as before that check
// existed, which its parity test compares against.

// skippedUnchanged is the full path's check before its write: a report that
// would rewrite the row with what it holds (an adopting agent's running
// result, mostly) only announces the instance's progress, as the write would
// have done. blockedStates are the row states the write would refuse.
func (s *Store) skippedUnchanged(inst *Instance, st proto.InstanceStatus, updates map[string]any, blockedStates []string) bool {
	if slices.Contains(blockedStates, inst.State) || !reportChangesNothing(inst, st, updates) {
		return false
	}
	s.publishOwned(inst.TenantID, "instance", st.UUID, bus.ReasonProgress)
	return true
}

// reportChangesNothing reports whether a status report would leave inst's row
// as it is: every column the full path writes for it (updates) already holds
// that value, and the report moves neither the state, the phase nor the sleep
// level, so it records no timeline event, rolls nothing back and advances no
// generation. That is the running result an agent sends for each container it
// adopts after its own restart, which mostly matches the row it left. For
// such a report the full path's write would change only updated_at and then
// publish the instance's progress, so the caller publishes that and skips the
// write. A report naming cards to rebind or a sleep target, or one that the
// full path writes conditionally on another table (a stop of a failed or
// pending-removal row), is never taken for one; nor is a report with no
// state, which the full path writes and announces differently.
func reportChangesNothing(inst *Instance, st proto.InstanceStatus, updates map[string]any) bool {
	if st.State == "" || len(st.GPUIdents) > 0 || st.SleepTarget != nil ||
		st.State != inst.State || st.Phase != inst.Phase || st.SleepLevel != inst.SleepLevel ||
		(st.State == proto.InstStopped && (inst.State == proto.InstFailed || inst.State == proto.InstPendingRemoval)) {
		return false
	}
	sch, err := instanceSchema()
	if err != nil {
		return false
	}
	row := reflect.ValueOf(inst).Elem()
	for column, value := range updates {
		field := sch.LookUpField(column)
		if field == nil {
			return false
		}
		current, _ := field.ValueOf(context.Background(), row)
		if !sameColumnValue(current, value) {
			return false
		}
	}
	return true
}

// sameColumnValue compares a row's field value with the value a report
// writes into its column: a pointer field (a nullable column) holds the
// value when it is set and equal; types must match exactly.
func sameColumnValue(current, written any) bool {
	v := reflect.ValueOf(current)
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return false
		}
		current = v.Elem().Interface()
	}
	return reflect.TypeOf(current) == reflect.TypeOf(written) && reflect.DeepEqual(current, written)
}
