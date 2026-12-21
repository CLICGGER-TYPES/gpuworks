package app

import (
	"context"
	"reflect"

	"gpuworks.ai/gpuworks/internal/proto"
)

// Parked model-file tasks.
//
// A task that cannot run yet waits in one of two queues of storageRuntime:
// waiting (its storage is not ready) or writerWaiting (another writer owns an
// overlapping path, or the copy limit is reached). Each queue holds the latest
// task for a key; a newer task from the server replaces the parked one. That is
// all the agent remembers about which task is current. Which report is current
// is the server's call: every status carries the task's TransferID and
// store.UpdateModelFileStatus drops the ones that name a superseded transfer.
//
// A queued task is retried from a snapshot (the storage check, or the return of
// a path owner). The snapshot only acts while its task is still the key's parked
// task, which is how eviction, a withdrawal or a newer task fence a retry that
// was already in flight.

func sameModelFileTask(a, b proto.ModelFileTask) bool {
	return reflect.DeepEqual(a, b)
}

// parkedLocked returns the task parked for key in either queue. s.mu is held.
func (s *storageRuntime) parkedLocked(key string) (proto.ModelFileTask, bool) {
	if task, ok := s.waiting[key]; ok {
		return task, true
	}
	task, ok := s.writerWaiting[key]
	return task, ok
}

func (s *storageRuntime) parked(key string) (proto.ModelFileTask, bool) {
	if s == nil {
		return proto.ModelFileTask{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.parkedLocked(key)
}

func (s *storageRuntime) isParked(task proto.ModelFileTask) bool {
	current, ok := s.parked(task.Key)
	return ok && sameModelFileTask(current, task)
}

func (s *storageRuntime) allParked() []proto.ModelFileTask {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	tasks := make([]proto.ModelFileTask, 0, len(s.waiting)+len(s.writerWaiting))
	for _, task := range s.waiting {
		tasks = append(tasks, task)
	}
	for _, task := range s.writerWaiting {
		tasks = append(tasks, task)
	}
	return tasks
}

// park makes task the key's parked task in the storage queue or the writer
// queue. A retry (the task came from a queue snapshot) parks again only while
// it is still the key's parked task, so it cannot put an outdated task back
// over a newer one or over an eviction.
func (s *storageRuntime) park(task proto.ModelFileTask, writer, retry bool) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if retry {
		if current, ok := s.parkedLocked(task.Key); !ok || !sameModelFileTask(current, task) {
			return false
		}
	}
	delete(s.waiting, task.Key)
	delete(s.writerWaiting, task.Key)
	if writer {
		s.writerWaiting[task.Key] = task
	} else {
		s.waiting[task.Key] = task
	}
	return true
}

func (m *nodeModels) parkWriterModelFile(task proto.ModelFileTask, retry bool) bool {
	return m.deps.storage().park(task, true, retry)
}

var parkWriterModelFileForTask = (*nodeModels).parkWriterModelFile

// settle removes the task's queue entry once the task has been dealt with
// (started, completed, failed or found running). A retry may only act on its
// own parked task: false means it was evicted or replaced meanwhile and the
// caller must do nothing. A fresh task is never refused; it removes only an
// entry with its own TransferID.
func (s *storageRuntime) settle(task proto.ModelFileTask, retry bool) bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, ok := s.parkedLocked(task.Key)
	if retry && (!ok || !sameModelFileTask(current, task)) {
		return false
	}
	if ok && current.TransferID == task.TransferID {
		delete(s.waiting, task.Key)
		delete(s.writerWaiting, task.Key)
	}
	return true
}

// drop forgets the task parked for key, so it does not run when its storage
// recovers after the model was deleted meanwhile.
func (s *storageRuntime) drop(key string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.waiting, key)
	delete(s.writerWaiting, key)
	s.mu.Unlock()
}

// dropTask forgets task if it is still the key's parked task.
func (s *storageRuntime) dropTask(task proto.ModelFileTask) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if current, ok := s.parkedLocked(task.Key); ok && sameModelFileTask(current, task) {
		delete(s.waiting, task.Key)
		delete(s.writerWaiting, task.Key)
	}
	s.mu.Unlock()
}

// dropTransfer forgets the task parked for key when it belongs to transferID.
// A stop for an earlier transfer arrives late and must not remove the task of
// the transfer that replaced it.
func (s *storageRuntime) dropTransfer(key, transferID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	if current, ok := s.parkedLocked(key); ok && current.TransferID == transferID {
		delete(s.waiting, key)
		delete(s.writerWaiting, key)
	}
	s.mu.Unlock()
}

// retryParkedModelFile runs a parked task from a queue snapshot. It runs the
// latest task parked for the key, picking up a changed rate limit or address
// list, and gives up when nothing is parked for the key any more or the parked
// task belongs to another transfer.
func (m *nodeModels) retryParkedModelFile(ctx context.Context, snapshot proto.ModelFileTask) {
	latest, ok := m.deps.storage().parked(snapshot.Key)
	if !ok || latest.TransferID != snapshot.TransferID {
		return
	}
	m.reconcileModelFileTask(ctx, latest, true)
}

// wakeModelWriters retries the tasks waiting for a path owner or a copy slot
// after a writer returned.
func (m *nodeModels) wakeModelWriters(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	waiting := m.deps.storage().writersParked()
	if len(waiting) == 0 {
		return
	}
	go func() {
		for _, task := range waiting {
			if ctx.Err() != nil {
				return
			}
			m.retryParkedModelFile(ctx, task)
		}
	}()
}

// writersParked is the tasks waiting for a path owner or a copy slot.
func (s *storageRuntime) writersParked() []proto.ModelFileTask {
	if s == nil {
		return nil
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	waiting := make([]proto.ModelFileTask, 0, len(s.writerWaiting))
	for _, task := range s.writerWaiting {
		waiting = append(waiting, task)
	}
	return waiting
}
