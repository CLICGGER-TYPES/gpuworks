package inferencecatalog

import (
	"errors"
	"io/fs"
	"testing"
)

func TestSelectedSpecCarriesItsAssetAndReadme(t *testing.T) {
	root := packageFixture(t)
	pkg, err := LoadPackage(root)
	if err != nil {
		t.Fatal(err)
	}
	m := pkg.Catalog.Models[0]
	catalog, tree, err := (Archive{Package: pkg, FS: root}).SelectSpec(m.ModelID, m.Specs[0].Name)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Models) != 1 || len(catalog.Models[0].Specs) != 1 {
		t.Fatal("selection expanded")
	}
	original := m.Specs[0].Assets[0].File
	catalog.Models[0].Specs[0].Assets[0].File = "changed-by-reader"
	if m.Specs[0].Assets[0].File != original {
		t.Fatal("selection mutated the shared archive")
	}
	for _, file := range []string{m.ReadmeEN, m.ReadmeZHCN, m.Specs[0].Assets[0].File} {
		if file == "" {
			continue
		}
		name := "models/" + m.ModelID + "/" + file
		got, err := fs.ReadFile(tree, name)
		if err != nil || string(got) != string(root[name].Data) {
			t.Fatalf("selected file %s: %v", file, err)
		}
	}
}

func TestSelectionRequiresTheExactSpecAndAllReferencedFiles(t *testing.T) {
	root := packageFixture(t)
	pkg, err := LoadPackage(root)
	if err != nil {
		t.Fatal(err)
	}
	a := Archive{Package: pkg, FS: root}
	m := pkg.Catalog.Models[0]
	s := m.Specs[0]
	for _, tc := range []struct{ model, spec string }{
		{"unknown/model", s.Name}, {m.ModelID, "missing"},
	} {
		if _, tree, err := a.SelectSpec(tc.model, tc.spec); !errors.Is(err, fs.ErrNotExist) || tree != nil {
			t.Fatalf("unexpected selection %s:%s: %v", tc.model, tc.spec, err)
		}
	}
	delete(root, "models/"+m.ModelID+"/"+s.Assets[0].File)
	if _, tree, err := a.SelectSpec(m.ModelID, s.Name); !errors.Is(err, fs.ErrNotExist) || tree != nil {
		t.Fatalf("export without attachment: %v", err)
	}
	if raw, err := BuildPackageArchive(pkg.Catalog, nil); err == nil || len(raw) != 0 {
		t.Fatal("an incomplete package must not be downloadable")
	}
}
