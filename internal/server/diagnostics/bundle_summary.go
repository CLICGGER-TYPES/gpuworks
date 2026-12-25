package diagnostics

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
)

const maxSummaryEvents = 100

// summaryEventCodes are the events the timeline shows besides the ones that
// carry a failure.
var summaryEventCodes = map[string]bool{
	"REPLICA_REBUILT":          true,
	"UNIT_RETRY_EXHAUSTED":     true,
	"DEPLOYMENT_UNSCHEDULABLE": true,
	"DEPLOYMENT_EDITED":        true,
	"INSTANCE_REMOVED":         true,
}

// eventTime is when an event record was written; zero when it does not say.
func eventTime(e map[string]any) time.Time {
	at, _ := time.Parse(time.RFC3339Nano, strField(e, "CreatedAt"))
	return at
}

// renderBundleSummary produces summary.md for the archive root using only
// already-collected bundle metadata, redacted database snapshots, and staged
// node doctor reports. It never performs extra RPCs or database queries.
func renderBundleSummary(b Bundle, docs map[string]any, workDir string) string {
	var sb strings.Builder
	write := func(format string, args ...any) { fmt.Fprintf(&sb, format+"\n", args...) }

	write("# GPUWorks Diagnostics Summary")
	write("")
	write("- **Bundle ID**: `%s`", b.ID)
	if b.Version != "" {
		write("- **Server Version**: `%s`", b.Version)
	}
	if b.RequestedBy != "" {
		write("- **Requested By**: `%s`", b.RequestedBy)
	}
	write("- **Window (UTC)**: `%s` to `%s`", b.From.UTC().Format(time.RFC3339), b.To.UTC().Format(time.RFC3339))
	write("- **Selected Scope**: %d deployment(s), %d instance(s), %d node(s) (doctor=%v)",
		len(b.Deployments), len(b.Instances), len(b.Nodes), b.Doctor)
	if len(b.Deployments) == 0 && len(b.Nodes) == 0 && len(b.Instances) == 0 {
		write("")
		write("> **WARNING**: No deployments, instances, or nodes were selected for this bundle. It contains server logs and cluster metadata only.")
	}

	// Non-passing collection items (gaps/warnings).
	var gaps []BundleItem
	for _, it := range b.Items {
		if it.Status != proto.CheckPass {
			gaps = append(gaps, it)
		}
	}
	if len(gaps) > 0 {
		write("")
		write("## Collection Gaps & Warnings")
		write("")
		write("| Item | Status | Code | Note |")
		write("| --- | --- | --- | --- |")
		for _, it := range gaps {
			note := it.Evidence
			if note == "" {
				note = it.Message()
			}
			write("| `%s` | `%s` | `%s` | %s |", it.Path, it.Status, it.Code, sanitizeCell(note))
		}
	}

	// Deployments table.
	if deps := sliceOfMaps(docs["deployments"]); len(deps) > 0 {
		write("")
		write("## Selected Deployments")
		write("")
		write("| ID | Name | State | Engine | Image | Template Deviated |")
		write("| --- | --- | --- | --- | --- | --- |")
		for _, d := range deps {
			write("| %v | `%s` | `%s` | `%s` | `%s` | %v |",
				d["ID"], sanitizeCell(strField(d, "Name")), strField(d, "State"),
				sanitizeCell(strField(d, "Engine")), sanitizeCell(strField(d, "Image")), boolField(d, "TemplateDeviated"))
		}
	}

	// Nodes & Doctor summary.
	nodeMap := map[string]map[string]any{}
	for _, n := range sliceOfMaps(docs["nodes"]) {
		if uuid := strField(n, "UUID"); uuid != "" {
			nodeMap[uuid] = n
		}
	}
	if len(b.Nodes) > 0 || len(nodeMap) > 0 {
		write("")
		write("## Nodes & Doctor Overview")
		write("")
		write("| Node | State | Arch / OS | Vendor / GPUs | Driver | Host Memory / Page / THP / shm | Doctor Findings |")
		write("| --- | --- | --- | --- | --- | --- | --- |")
		listed := map[string]bool{}
		emitNode := func(uuid string, selected bool) {
			if listed[uuid] {
				return
			}
			listed[uuid] = true
			n := nodeMap[uuid]
			name := strField(n, "Name")
			if name == "" {
				name = uuid
			}
			if selected {
				name += " (selected)"
			}
			state := strField(n, "State")
			archOS := strings.TrimSpace(strField(n, "Arch") + " " + strField(n, "Kernel"))
			vendorGPU := "-"
			if n != nil {
				vendorGPU = fmt.Sprintf("%s ×%v", strField(n, "GPUVendor"), n["GPUCount"])
			}
			driver := strField(n, "GPUDriver")
			hostSummary := "-"
			findingsSummary := "-"
			if selected && workDir != "" {
				if raw, err := os.ReadFile(filepath.Join(workDir, "nodes", uuid, "doctor.json")); err == nil {
					var rep proto.DoctorReport
					if json.Unmarshal(raw, &rep) == nil {
						hostSummary = formatDoctorHostSummary(rep.Host)
						findingsSummary = formatDoctorFindingsSummary(rep.Findings)
					}
				}
			}
			write("| `%s` | `%s` | `%s` | %s | `%s` | %s | %s |",
				sanitizeCell(name), sanitizeCell(state), sanitizeCell(archOS),
				sanitizeCell(vendorGPU), sanitizeCell(driver),
				sanitizeCell(hostSummary), sanitizeCell(findingsSummary))
		}
		for _, uuid := range b.Nodes {
			emitNode(uuid, true)
		}
		for _, n := range sliceOfMaps(docs["nodes"]) {
			if uuid := strField(n, "UUID"); uuid != "" {
				emitNode(uuid, false)
			}
		}
	}

	// Failure & key lifecycle events timeline.
	if events := sliceOfMaps(docs["events"]); len(events) > 0 {
		var keyEvents []map[string]any
		for _, e := range events {
			code := strField(e, "Code")
			dataStr := strField(e, "Data")
			if strings.Contains(dataStr, `"failure"`) || summaryEventCodes[code] {
				keyEvents = append(keyEvents, e)
			}
		}
		// The records come deployment by deployment; the timeline is one.
		slices.SortStableFunc(keyEvents, func(a, b map[string]any) int {
			return eventTime(a).Compare(eventTime(b))
		})
		if len(keyEvents) > 0 {
			write("")
			write("## Key Failures & Lifecycle Events")
			write("")
			if len(keyEvents) > maxSummaryEvents {
				write("_Showing latest %d of %d key events._", maxSummaryEvents, len(keyEvents))
				write("")
				keyEvents = keyEvents[len(keyEvents)-maxSummaryEvents:]
			}
			write("| Time (UTC) | Code | Deployment | Instance | Summary |")
			write("| --- | --- | --- | --- | --- |")
			for _, e := range keyEvents {
				inst := strField(e, "InstanceUUID")
				if len(inst) > 12 {
					inst = inst[:12]
				}
				write("| `%s` | `%s` | %v | `%s` | %s |",
					strField(e, "CreatedAt"), strField(e, "Code"),
					e["DeploymentID"], inst, sanitizeCell(summarizeEventData(strField(e, "Data"))))
			}
		}
	}

	return sb.String()
}

func formatDoctorHostSummary(h *proto.DoctorHost) string {
	if h == nil {
		return "-"
	}
	parts := []string{}
	if h.MemTotalBytes > 0 {
		parts = append(parts, fmt.Sprintf("RAM %.0f/%.0f GiB",
			float64(h.MemAvailBytes)/(1<<30), float64(h.MemTotalBytes)/(1<<30)))
	}
	if h.PageSizeBytes > 0 {
		parts = append(parts, fmt.Sprintf("page=%dKiB", h.PageSizeBytes/1024))
	}
	if h.THPEnabled != "" || h.THPShmemEnabled != "" {
		parts = append(parts, fmt.Sprintf("thp=%s/%s", h.THPEnabled, h.THPShmemEnabled))
	}
	if h.Shm != nil && h.Shm.TotalBytes > 0 {
		shm := fmt.Sprintf("shm=%.0fGiB", float64(h.Shm.TotalBytes)/(1<<30))
		if h.Shm.MountOptions != "" {
			shm += "(" + h.Shm.MountOptions + ")"
		}
		parts = append(parts, shm)
	}
	if len(parts) == 0 {
		return "-"
	}
	return strings.Join(parts, ", ")
}

func formatDoctorFindingsSummary(findings []proto.DoctorFinding) string {
	if len(findings) == 0 {
		return "none"
	}
	parts := make([]string, 0, min(len(findings), 5))
	for i, f := range findings {
		if i >= 5 {
			parts = append(parts, fmt.Sprintf("+%d more", len(findings)-5))
			break
		}
		parts = append(parts, fmt.Sprintf("%s:%s", f.Status, f.Code))
	}
	return strings.Join(parts, ", ")
}

func summarizeEventData(raw string) string {
	if raw == "" {
		return "-"
	}
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) != nil {
		return truncateSummary(raw, 160)
	}
	parts := []string{}
	if st := strField(m, "state"); st != "" {
		parts = append(parts, "state="+st)
	}
	if dur, ok := m["prev_duration_ms"].(float64); ok && dur > 0 {
		parts = append(parts, fmt.Sprintf("after=%.0fs", dur/1000))
	}
	if f, ok := m["failure"].(map[string]any); ok {
		if code := strField(f, "code"); code != "" {
			parts = append(parts, "failure="+code)
		}
		if causes, ok := f["causes"].([]any); ok && len(causes) > 0 {
			var codes []string
			for _, c := range causes {
				if cm, ok := c.(map[string]any); ok {
					if cc := strField(cm, "code"); cc != "" {
						codes = append(codes, cc)
					}
				}
			}
			if len(codes) > 0 {
				parts = append(parts, "causes="+strings.Join(codes, "+"))
			}
		}
	}
	if detail := strField(m, "detail"); detail != "" {
		parts = append(parts, truncateSummary(detail, 120))
	} else if fields := strField(m, "fields"); fields != "" {
		parts = append(parts, "fields="+fields)
	}
	if len(parts) == 0 {
		return truncateSummary(raw, 120)
	}
	return strings.Join(parts, "; ")
}

func sliceOfMaps(v any) []map[string]any {
	if v == nil {
		return nil
	}
	if direct, ok := v.([]map[string]any); ok {
		return direct
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var out []map[string]any
	if json.Unmarshal(raw, &out) != nil {
		return nil
	}
	return out
}

func strField(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

func boolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	b, _ := m[key].(bool)
	return b
}

func sanitizeCell(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	s = strings.ReplaceAll(s, "|", "\\|")
	return strings.TrimSpace(s)
}

func truncateSummary(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return strings.ToValidUTF8(s[:maxLen], "") + "…"
}
