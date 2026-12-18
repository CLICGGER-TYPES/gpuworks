package app

import (
	"context"
	"path/filepath"

	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/memberdata"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func (a *App) dataMaterials(ha haRuntime, catalog *packages.Store) *memberdata.Materials {
	m := memberdata.NewMaterials(a.materialHolder(ha != nil))
	catalog.SetMaterials(m)
	return m
}

func modelLogoHooks(dir string, m *memberdata.Materials) api.ModelLogoHooks {
	hooks := api.ModelLogoHooks{Dir: dir}
	if m == nil || !m.Replicated() {
		return hooks
	}
	hooks.Keep = func(ctx context.Context, digest, path string, size int64) error {
		_, err := m.Keep(ctx, memberdata.ClassModelLogo, memberdata.Content{Path: path, SHA256: digest, Size: size, Name: filepath.Base(path)})
		return err
	}
	hooks.Fetch = func(ctx context.Context, digest, path string) error {
		err := m.Fetch(ctx, memberdata.Ref{Class: memberdata.ClassModelLogo, Name: filepath.Base(path), SHA256: digest}, path)
		if err != nil && memberdata.FetchFailed(err) {
			return messages.MaterialNotOnThisMember(string(memberdata.ClassModelLogo), digest)
		}
		return err
	}
	return hooks
}

func benchmarkTokenizerKeeper(m *memberdata.Materials) func(ctx context.Context, digest, path string, size int64) error {
	if m == nil || !m.Replicated() {
		return nil
	}
	return func(ctx context.Context, digest, path string, size int64) error {
		_, err := m.Keep(ctx, memberdata.ClassBenchmarkInput, memberdata.Content{Path: path, SHA256: digest, Size: size, Name: filepath.Base(path)})
		return err
	}
}

func benchmarkDetailFetcher(m *memberdata.Materials) func(ctx context.Context, name, digest, path string) error {
	if m == nil || !m.Replicated() {
		return nil
	}
	return func(ctx context.Context, name, digest, path string) error {
		err := m.Fetch(ctx, memberdata.Ref{Class: memberdata.ClassBenchmarkDetail, Name: name, SHA256: digest}, path)
		if err != nil && memberdata.FetchFailed(err) {
			return messages.MaterialNotOnThisMember(string(memberdata.ClassBenchmarkDetail), digest)
		}
		return err
	}
}
