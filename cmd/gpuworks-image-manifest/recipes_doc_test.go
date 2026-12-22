package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRunnerRecipeTablesMatchMatrix(t *testing.T) {
	data, err := os.ReadFile(matrixPath)
	if err != nil {
		t.Fatal(err)
	}
	matrix, err := decodeMatrix(data)
	if err != nil {
		t.Fatal(err)
	}

	platformLabels := map[string]string{
		"linux/amd64":  "amd64",
		"linux/arm64":  "arm64",
		"darwin/arm64": "macOS arm64",
	}
	want := make(map[string][]string, len(matrix.Items))
	for _, item := range matrix.Items {
		platforms := item.Platforms
		if len(platforms) == 0 {
			platforms = matrix.Defaults.Platforms
		}
		tag := item.ID + "-" + item.Revision
		for _, platform := range platforms {
			label, ok := platformLabels[platform]
			if !ok {
				t.Fatalf("%s: no recipe table label for platform %q", tag, platform)
			}
			want[tag] = append(want[tag], label)
		}
		slices.Sort(want[tag])
	}

	documented := make(map[string]map[string]int, 2)
	for _, doc := range []struct {
		directory string
		header    string
	}{
		{"docs", "| Runner 标签 | 平台 |"},
		{"docs-en", "| Runner tag | Platforms |"},
	} {
		t.Run(doc.directory, func(t *testing.T) {
			path := filepath.Join("..", "..", doc.directory, "dev", "runner-image-recipes.md")
			page, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			documented[doc.directory] = checkRunnerRecipeRows(t, string(page), doc.header, want)
		})
	}
	for tag := range documented["docs"] {
		if documented["docs-en"][tag] == 0 {
			t.Errorf("runner tag %s is documented in docs/ but missing from docs-en/", tag)
		}
	}
	for tag := range documented["docs-en"] {
		if documented["docs"][tag] == 0 {
			t.Errorf("runner tag %s is documented in docs-en/ but missing from docs/", tag)
		}
	}
}

func checkRunnerRecipeRows(t *testing.T, page, header string, want map[string][]string) map[string]int {
	t.Helper()
	seen := make(map[string]int, len(want))
	inTable := false
	for index, line := range strings.Split(page, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, header) {
			inTable = true
			continue
		}
		if !strings.HasPrefix(line, "|") {
			inTable = false
		}
		if !inTable || strings.HasPrefix(line, "|---") {
			continue
		}
		// Only the recipe tables have this header. Historical artifacts and
		// examples use separate tables, and descriptions can contain pipes.
		cells := strings.SplitN(line, "|", 5)
		if len(cells) < 5 {
			t.Errorf("line %d: expected a runner tag and a platform column", index+1)
			continue
		}
		tagCell := strings.TrimSpace(cells[1])
		tag, _, closed := strings.Cut(strings.TrimPrefix(tagCell, "`"), "`")
		if !strings.HasPrefix(tagCell, "`") || !closed {
			t.Errorf("line %d: expected an inline runner tag in %q", index+1, tagCell)
			continue
		}
		expected, exists := want[tag]
		if !exists {
			t.Errorf("line %d: runner tag %s is absent from the matrix", index+1, tag)
			continue
		}
		if first := seen[tag]; first != 0 {
			t.Errorf("line %d: duplicate runner tag %s, first listed on line %d", index+1, tag, first)
			continue
		}
		seen[tag] = index + 1
		platforms := strings.Split(cells[2], ",")
		for i, platform := range platforms {
			platforms[i] = strings.TrimSpace(platform)
		}
		slices.Sort(platforms)
		if !slices.Equal(platforms, expected) {
			t.Errorf("line %d: %s platforms = %v, want %v", index+1, tag, platforms, expected)
		}
	}
	if len(seen) == 0 {
		t.Fatal("no runner recipe rows were parsed")
	}
	return seen
}
