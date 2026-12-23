package deployment

import (
	"fmt"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/modelmeta"
	"gpuworks.ai/gpuworks/internal/server/store"
)

const (
	directoryURL  = "http://files.idc/org/model"
	readDirectory = "read " + directoryURL
	findDirectory = "find url:org/model@/"
	moveDirectory = "move 3 to " + directoryURL
)

// newDirectoryFake is a registration of a directory that holds 5 bytes of
// weights.
func newDirectoryFake() *modelRegisterFake {
	f := newModelRegisterFake()
	f.preview = modelmeta.DirectoryPreview{SourceURL: directoryURL, SourceID: "org/model", Name: "model", WeightBytes: 5}
	return f
}

// registeredElsewhere is the model that has the directory's id, with weights
// of size bytes at another address.
func registeredElsewhere(size int64) *store.Model {
	return &store.Model{ID: 3, Source: "url", SourceID: "org/model", SourceURL: "http://old.idc/org/model", WeightBytes: size}
}

// Every refusal comes after exactly the steps that decide it, with the later
// checks left something to refuse. Only a write that failed after the address
// was moved leaves one behind.
func TestRegisterDirectoryRefusals(t *testing.T) {
	params := map[string]any{"url": directoryURL, "detail": "the model source could not be read"}
	taken := modelRefusal{kind: KindConflict, code: messages.ErrorModelSourceIDTaken,
		text: "another model is registered under this source id from a different directory", params: map[string]any{"model_id": uint(3)}}
	disk := modelRefusal{kind: KindInternal, is: errRegisterDisk}
	unread := func(cause error) func(*modelRegisterFake) {
		return func(f *modelRegisterFake) { f.errs["read  "+directoryURL+" "] = fmt.Errorf("%w: dial tcp", cause) }
	}
	for name, tc := range map[string]struct {
		req   DirectoryModel
		set   func(*modelRegisterFake)
		want  modelRefusal
		calls []string
	}{
		"the name": {req: DirectoryModel{Name: "a\nb"}, want: nameRefusal},
		"no URL": {req: DirectoryModel{SourceURL: " ", SourceID: "org/model"},
			want: modelRefusal{kind: KindInvalid, code: messages.ErrorModelSourceURLRequired, text: "source_url is required"}},
		"not an HTTP URL": {req: DirectoryModel{SourceURL: " " + directoryURL + " "}, set: unread(modelmeta.ErrDirectoryURLInvalid),
			want: modelRefusal{kind: KindInvalid, code: messages.ErrorModelSourceURLInvalid,
				text: "model directory URL must be an absolute HTTP or HTTPS URL without embedded credentials"},
			calls: []string{"read  " + directoryURL + " "}},
		"not a model": {req: DirectoryModel{SourceURL: " " + directoryURL + " "}, set: unread(modelmeta.ErrDirectoryNotAModel),
			want: modelRefusal{kind: KindInvalid, code: messages.ErrorHTTPDirectoryNotAModel,
				text: "the directory lists no files, or its config.json does not parse", params: params},
			calls: []string{"read  " + directoryURL + " "}},
		"too large": {req: DirectoryModel{SourceURL: " " + directoryURL + " "}, set: unread(modelmeta.ErrDirectoryTooLarge),
			want: modelRefusal{kind: KindInvalid, code: messages.ErrorHTTPDirectoryTooLarge,
				text: "the directory has more files or nesting than a model repository can have", params: params},
			calls: []string{"read  " + directoryURL + " "}},
		"unreachable": {req: DirectoryModel{SourceURL: " " + directoryURL + " "}, set: unread(modelmeta.ErrDirectoryUnreachable),
			want: modelRefusal{kind: KindUpstream, code: messages.ErrorHTTPDirectoryUnreachable,
				text: "the directory could not be read as an HTTP directory index", params: params},
			calls: []string{"read  " + directoryURL + " "}},
		"no source id": {req: DirectoryModel{SourceURL: directoryURL, SourceID: " "},
			set:   func(f *modelRegisterFake) { f.preview.SourceID, f.preview.Name = "", tooLongName },
			want:  modelRefusal{kind: KindInvalid, code: messages.ErrorModelSourceIDRequired, text: "source_id is required"},
			calls: []string{readDirectory}},
		"the directory's name": {req: DirectoryModel{SourceURL: directoryURL},
			set: func(f *modelRegisterFake) { f.preview.Name = tooLongName }, want: nameRefusal, calls: []string{readDirectory}},
		"the name taken from the source id": {req: DirectoryModel{SourceURL: directoryURL, SourceID: tooLongName},
			set: func(f *modelRegisterFake) { f.preview.Name = "" }, want: nameRefusal, calls: []string{readDirectory}},
		"unreadable models": {req: DirectoryModel{SourceURL: directoryURL},
			set: func(f *modelRegisterFake) { f.errs[findDirectory] = errRegisterDisk }, want: disk, calls: []string{readDirectory, findDirectory}},
		"an id of other weights": {req: DirectoryModel{SourceURL: directoryURL},
			set: func(f *modelRegisterFake) { f.existing = registeredElsewhere(4) }, want: taken, calls: []string{readDirectory, findDirectory}},
		"an id of weights never sized": {req: DirectoryModel{SourceURL: directoryURL},
			set:  func(f *modelRegisterFake) { f.existing, f.preview.WeightBytes = registeredElsewhere(0), 0 },
			want: taken, calls: []string{readDirectory, findDirectory}},
		"an address not written": {req: DirectoryModel{SourceURL: directoryURL},
			set: func(f *modelRegisterFake) {
				f.existing, f.errs[moveDirectory] = registeredElsewhere(5), errRegisterDisk
			},
			want: disk, calls: []string{readDirectory, findDirectory, moveDirectory}},
		"facts not written": {req: DirectoryModel{SourceURL: directoryURL},
			set:  func(f *modelRegisterFake) { f.existing, f.errs["write"] = registeredElsewhere(5), errRegisterDisk },
			want: disk, calls: []string{readDirectory, findDirectory, moveDirectory, readHub, "write"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDirectoryFake()
			if tc.set != nil {
				tc.set(f)
			}
			got, err := f.registrar().Directory(lifecycleRequest(t), f.read, tc.req)
			tc.want.check(t, err)
			f.wantCalls(t, tc.calls...)
			if got != nil || f.written != nil {
				t.Fatalf("a refused registration answered %+v and wrote %+v", got, f.written)
			}
		})
	}
}

// A directory's model has no revision and the address the directory was read
// at. The facts of the one registered under its id are replaced, after its
// address when the directory moved.
func TestRegisterDirectoryStores(t *testing.T) {
	facts := &modelmeta.Meta{WeightBytes: 5, LogoURL: "logo", ResolvedRevision: "0123abcd"}
	stored := store.Model{Source: "url", SourceID: "org/model", SourceURL: directoryURL, Name: "model", WeightBytes: 5, LogoPath: "logo.png"}
	sameAddress := registeredElsewhere(4)
	sameAddress.SourceURL = directoryURL
	for name, tc := range map[string]struct {
		req      DirectoryModel
		existing *store.Model
		meta     *modelmeta.Meta
		err      error // of the read of the source
		want     store.Model
		notice   string
		calls    []string
	}{
		"new": {meta: facts, want: stored, calls: []string{readDirectory, findDirectory, readHub, `download "logo"`, "write"}},
		"at its own address, whatever it weighs": {existing: sameAddress, meta: facts, want: stored,
			calls: []string{readDirectory, findDirectory, readHub, `download "logo"`, "write"}},
		"moved": {existing: registeredElsewhere(5), meta: facts, want: stored,
			calls: []string{readDirectory, findDirectory, moveDirectory, readHub, `download "logo"`, "write"}},
		"named by the request": {req: DirectoryModel{SourceID: " by/hand ", Name: " named "}, meta: facts,
			want:  store.Model{Source: "url", SourceID: "by/hand", SourceURL: directoryURL, Name: "named", WeightBytes: 5, LogoPath: "logo.png"},
			calls: []string{readDirectory, "find url:by/hand@/", "source of by/hand", `download "logo"`, "write"}},
		"with no answer": {want: store.Model{Source: "url", SourceID: "org/model", SourceURL: directoryURL, Name: "model"},
			notice: messages.ErrorModelMetadataUnreachable, calls: []string{readDirectory, findDirectory, readHub, "write"}},
		"with a failed read": {err: errRegisterDisk, want: store.Model{Source: "url", SourceID: "org/model", SourceURL: directoryURL, Name: "model"},
			calls: []string{readDirectory, findDirectory, readHub, "write"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDirectoryFake()
			f.existing, f.meta, f.errs[readHub] = tc.existing, tc.meta, tc.err
			tc.req.SourceURL = directoryURL
			got, err := f.registrar().Directory(lifecycleRequest(t), f.read, tc.req)
			f.wantRegistered(t, got, err, tc.want, tc.notice)
			f.wantCalls(t, tc.calls...)
		})
	}
}
