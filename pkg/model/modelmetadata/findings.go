package modelmetadata

import (
	"slices"
	"strings"
)

// Finding is one problem noticed in a model directory. Check is a lower_snake
// check id: an issue code, or one of the Check* ids below.
type Finding struct {
	Check  string `json:"check"`
	Path   string `json:"path,omitempty"`
	Detail string `json:"detail,omitempty"`
}

// Check ids of the findings Report.Findings derives from its entries. A file
// the model's own files name (an index's shard, a component directory) and
// one only a GPUWorks component contract asks for are separate checks, so
// registration policy can treat them apart.
const (
	CheckModelComponent       = "model_component"
	CheckNoModelEntry         = "no_model_entry"
	CheckMultipleModelEntries = "multiple_model_entries"
	CheckDeclaredFileMissing  = "declared_file_missing"
	CheckContractFileMissing  = "contract_file_missing"
	CheckIncompleteEntry      = "incomplete_entry"
)

// Check ids of the findings a node's walk of the directory's bytes reports.
const (
	CheckUnfinishedDownload = "unfinished_download"
	CheckEmptyModelDir      = "empty_model_directory"
)

// Recognized reports whether the directory identifies exactly one complete
// model entry, which ordinary registration requires.
func (r Report) Recognized() bool {
	return len(r.Entries) == 1 && !r.Entries[0].Incomplete
}

// Findings lists what kept the report from recognizing exactly one complete
// entry, and every issue the rules noticed.
func (r Report) Findings() []Finding {
	var out []Finding
	switch {
	case r.Component && len(r.Entries) == 0:
		out = append(out, Finding{Check: CheckModelComponent})
	case len(r.Entries) == 0:
		out = append(out, Finding{Check: CheckNoModelEntry})
	case len(r.Entries) > 1:
		for _, entry := range r.Entries {
			name := entry.Path
			if len(entry.Files) > 0 {
				name = entry.Files[0]
			}
			out = append(out, Finding{Check: CheckMultipleModelEntries, Path: name, Detail: entry.Format})
		}
	}
	explained := false
	for _, entry := range r.Entries {
		for _, name := range entry.Missing {
			check := CheckDeclaredFileMissing
			if slices.Contains(entry.ContractMissing, name) {
				check = CheckContractFileMissing
			}
			out = append(out, Finding{Check: check, Path: name})
			explained = true
		}
	}
	for _, issue := range r.Issues {
		out = append(out, Finding{Check: issue.Code, Path: issue.Path, Detail: issue.Detail})
		explained = explained || issue.Code != "unknown_task"
	}
	if len(r.Entries) == 1 && r.Entries[0].Incomplete && !explained {
		out = append(out, Finding{Check: CheckIncompleteEntry, Path: r.Entries[0].Path})
	}
	return uniqueFindings(out)
}

// uniqueFindings drops repeats: several rules may report the same file, and
// "." and "" both name the directory itself.
func uniqueFindings(findings []Finding) []Finding {
	seen := map[Finding]bool{}
	out := findings[:0]
	for _, f := range findings {
		key := f
		if key.Path == "." {
			key.Path = ""
		}
		if !seen[key] {
			seen[key] = true
			out = append(out, f)
		}
	}
	return out
}

// DirInspection is what a node finds in one model directory: the rules'
// report, every finding, and the directory's size. It states facts only;
// whether the directory may be registered is the server's call.
type DirInspection struct {
	StorageID uint   `json:"storage_id,omitempty"`
	Path      string `json:"path"`
	SizeBytes int64  `json:"size_bytes"`
	// Revision is the commit a huggingface download left in the directory,
	// when all its files share one.
	Revision string    `json:"revision,omitempty"`
	Report   Report    `json:"report"`
	Findings []Finding `json:"findings,omitempty"`
}

// Complete reports whether the directory holds exactly one complete model
// entry and whole bytes - nothing still being written, not empty - which is
// what ordinary registration requires.
func (i DirInspection) Complete() bool {
	return i.Report.Recognized() && !slices.ContainsFunc(i.Findings, func(f Finding) bool {
		return f.Check == CheckUnfinishedDownload || f.Check == CheckEmptyModelDir
	})
}

// FindingsText renders findings for a log or an English fallback message.
func FindingsText(findings []Finding) string {
	lines := make([]string, 0, len(findings))
	for _, f := range findings {
		line := strings.ReplaceAll(f.Check, "_", " ")
		if f.Path != "" && f.Path != "." {
			line = f.Path + ": " + line
		}
		if f.Detail != "" {
			line += " (" + f.Detail + ")"
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}
