package deployment

import (
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

// sourceIDFake answers err to every change, and records the ids asked for.
type sourceIDFake struct {
	err   error
	asked []string
}

func (f *sourceIDFake) SetModelSourceID(id uint, sourceID string) (*store.Model, bool, error) {
	f.asked = append(f.asked, sourceID)
	if f.err != nil {
		return nil, false, f.err
	}
	return &store.Model{ID: id, SourceID: sourceID}, true, nil
}

// An id that cannot be stored is refused before the store is asked, and what
// the store refuses keeps its text.
func TestChangeModelSourceIDRefusals(t *testing.T) {
	unusable := func(detail string) modelRefusal {
		return modelRefusal{kind: KindInvalid, code: messages.ErrorModelSourceIDInvalid, text: detail, params: map[string]any{"detail": detail}}
	}
	text := func(value string) *string { return &value }
	for name, tc := range map[string]struct {
		requested *string
		err       error
		want      modelRefusal
	}{
		"missing":                    {nil, nil, unusable("source_id is required")},
		"empty":                      {text(" / "), nil, unusable("source_id must not be empty")},
		"too long":                   {text(strings.Repeat("a", 256)), nil, unusable("source_id must be at most 255 bytes")},
		"not UTF-8":                  {text("a\xffb"), nil, unusable("source_id must be valid UTF-8")},
		"a control character":        {text("a\x07b"), nil, unusable("source_id must not contain control characters")},
		"no such model":              {text("x"), store.ErrNotFound, modelRefusal{kind: KindNotFound, is: store.ErrNotFound}},
		"a public repository":        {text("x"), store.ErrModelSourceIDFixed, modelRefusal{kind: KindInvalid, code: messages.ErrorModelSourceIDFixed, text: store.ErrModelSourceIDFixed.Error()}},
		"another model's":            {text("x"), &store.ModelSourceIDTakenError{ModelID: 3}, modelRefusal{kind: KindConflict, code: messages.ErrorModelSourceIDTaken, text: "model 3 already has this source id", params: map[string]any{"model_id": uint(3)}}},
		"a transfer in progress":     {text("x"), store.ErrModelTransferActive, modelRefusal{kind: KindConflict, code: messages.ErrorModelTransferActive, text: store.ErrModelTransferActive.Error()}},
		"a store that did not write": {text("x"), errRegisterDisk, modelRefusal{kind: KindInternal, is: errRegisterDisk}},
	} {
		t.Run(name, func(t *testing.T) {
			f := &sourceIDFake{err: tc.err}
			got, err := ChangeModelSourceID(f, 7, tc.requested)
			tc.want.check(t, err)
			if got != nil || (len(f.asked) != 0) != (tc.err != nil) {
				t.Fatalf("answered %+v after asking for %q", got, f.asked)
			}
		})
	}
}

func TestChangeModelSourceIDStoresItTrimmed(t *testing.T) {
	requested := "  /Qwen/Qwen3-0.6B/ "
	got, err := ChangeModelSourceID(&sourceIDFake{}, 7, &requested)
	if err != nil || got.ID != 7 || got.SourceID != "Qwen/Qwen3-0.6B" {
		t.Fatalf("changed = %+v, %v", got, err)
	}
}
