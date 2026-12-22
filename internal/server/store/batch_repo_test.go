package store

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/batch"
)

func TestBatchRepoNilSafety(t *testing.T) {
	var nilStore *Store
	if got := nilStore.BatchRepo(); got != nil {
		t.Fatalf("nil Store.BatchRepo() = %v, want nil", got)
	}
	var nilRepo *BatchRepo
	if err := nilRepo.CreateFile(batch.File{}); !errors.Is(err, errNilBatchStore) {
		t.Fatalf("CreateFile on nil repo: got %v, want errNilBatchStore", err)
	}
	if _, err := nilRepo.GetFile(1, "f"); !errors.Is(err, errNilBatchStore) {
		t.Fatalf("GetFile on nil repo: got %v, want errNilBatchStore", err)
	}
	if _, err := nilRepo.ListFiles(batch.Owner{}, "", "", 10); !errors.Is(err, errNilBatchStore) {
		t.Fatalf("ListFiles on nil repo: got %v, want errNilBatchStore", err)
	}
	if err := nilRepo.DeleteFile(1, "f"); !errors.Is(err, errNilBatchStore) {
		t.Fatalf("DeleteFile on nil repo: got %v, want errNilBatchStore", err)
	}
	if err := nilRepo.CreateBatch(batch.Batch{}); !errors.Is(err, errNilBatchStore) {
		t.Fatalf("CreateBatch on nil repo: got %v, want errNilBatchStore", err)
	}
	if _, err := nilRepo.GetBatch(1, "b"); !errors.Is(err, errNilBatchStore) {
		t.Fatalf("GetBatch on nil repo: got %v, want errNilBatchStore", err)
	}
	if _, err := nilRepo.Unfinished(); !errors.Is(err, errNilBatchStore) {
		t.Fatalf("Unfinished on nil repo: got %v, want errNilBatchStore", err)
	}
	if err := nilRepo.SaveProgress(context.Background(), "b", batch.Progress{}); !errors.Is(err, errNilBatchStore) {
		t.Fatalf("SaveProgress on nil repo: got %v, want errNilBatchStore", err)
	}
	if err := nilRepo.Finish("b", batch.Finish{At: time.Now()}); !errors.Is(err, errNilBatchStore) {
		t.Fatalf("Finish on nil repo: got %v, want errNilBatchStore", err)
	}
	if _, err := nilRepo.PriorityClassExists("batch"); !errors.Is(err, errNilBatchStore) {
		t.Fatalf("PriorityClassExists on nil repo: got %v, want errNilBatchStore", err)
	}
}

func TestClassifyBatchAuthError(t *testing.T) {
	other := errors.New("other")
	for _, tc := range []struct {
		in, want error
	}{
		{fmt.Errorf("wrap: %w", ErrTenantDisabled), batch.ErrTenantDisabled},
		{fmt.Errorf("wrap: %w", ErrUserDisabled), batch.ErrUserDisabled},
		{fmt.Errorf("wrap: %w", ErrInvalidAPIKey), batch.ErrInvalidAPIKey},
		{other, other},
		{nil, nil},
	} {
		if got := ClassifyBatchAuthError(tc.in); !errors.Is(got, tc.want) {
			t.Errorf("ClassifyBatchAuthError(%v) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
