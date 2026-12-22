package deployment

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var (
	_ ModelRegisterStore = (*store.Store)(nil)
	_ ModelSourceIDs     = (*store.Store)(nil)
)

var errRegisterDisk = errors.New("disk I/O error")

// tooLongName is one character more than a model's name may have.
var tooLongName = strings.Repeat("a", MaxNameRunes+1)

// modelRegisterFake is modelRefreshFake with what a registration needs beside
// it: the model that already has the identity asked for (nil when none has),
// the directory at an address, and the last model that was written.
type modelRegisterFake struct {
	*modelRefreshFake
	existing *store.Model
	preview  modelmeta.DirectoryPreview
	written  *store.Model
}

func newModelRegisterFake() *modelRegisterFake {
	return &modelRegisterFake{modelRefreshFake: newModelRefreshFake("modelscope")}
}

func (f *modelRegisterFake) registrar() *ModelRegistrar { return NewModelRegistrar(f, f, f) }

func (f *modelRegisterFake) FindModelArtifact(sourceID, source, revision, subfolder string) (*store.Model, error) {
	if err := f.step(fmt.Sprintf("find %s:%s@%s/%s", source, sourceID, revision, subfolder)); err != nil {
		return nil, err
	}
	if f.existing == nil {
		return nil, store.ErrNotFound
	}
	row := *f.existing
	return &row, nil
}

func (f *modelRegisterFake) write(step string, m *store.Model) (*store.Model, error) {
	if err := f.step(step); err != nil {
		return nil, err
	}
	row := *m
	f.written = &row
	answer := row
	answer.ID = 9
	return &answer, nil
}

func (f *modelRegisterFake) RegisterModel(m *store.Model) (*store.Model, error) {
	return f.write("register", m)
}

func (f *modelRegisterFake) FindOrCreateModel(m *store.Model) (*store.Model, error) {
	return f.write("create", m)
}

func (f *modelRegisterFake) UpsertModel(m *store.Model) (*store.Model, error) {
	return f.write("write", m)
}

func (f *modelRegisterFake) SetModelSourceURL(id uint, sourceURL string) error {
	return f.step(fmt.Sprintf("move %d to %s", id, sourceURL))
}

// read is the DirectoryReader of f's directory.
func (f *modelRegisterFake) read(ctx context.Context, rawURL string) (*modelmeta.DirectoryPreview, error) {
	if err := f.stepIn(ctx, "read "+rawURL); err != nil {
		return nil, err
	}
	preview := f.preview
	return &preview, nil
}

// modelRefusal is what a refused registration answers: a code of its own with
// its params, or the error it wraps.
type modelRefusal struct {
	kind   Kind
	is     error
	code   string // empty when is is set
	text   string // is's own when empty
	params map[string]any
}

// nameRefusal is the refusal of a name that cannot be stored.
var nameRefusal = modelRefusal{kind: KindInvalid, code: messages.ErrorFieldInvalid,
	text:   "name must contain valid text without control characters and at most 256 characters",
	params: map[string]any{"field": "name", "detail": "must contain valid text without control characters and at most 256 characters"}}

func (want modelRefusal) check(t *testing.T, err error) {
	t.Helper()
	text := want.text
	if text == "" {
		text = want.is.Error()
	}
	if err == nil || KindOf(err) != want.kind || err.Error() != text || (want.is != nil && !errors.Is(err, want.is)) {
		t.Fatalf("err = %v (kind %d), want %q of kind %d", err, KindOf(err), text, want.kind)
	}
	var product *messages.ProductError
	if errors.As(err, &product) != (want.code != "") {
		t.Fatalf("err = %#v, want the code %q", err, want.code)
	}
	if product != nil && (product.Code() != want.code || !maps.Equal(product.Params(), want.params)) {
		t.Fatalf("refusal = %s %v, want %s %v", product.Code(), product.Params(), want.code, want.params)
	}
}
