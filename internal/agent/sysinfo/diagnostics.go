package sysinfo

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	dmesgHardwareMaxLines = 200
	dmesgHardwareMaxBytes = 64 << 10
	dmesgHardwareTimeout  = 3 * time.Second
	hccnLinksTotalTimeout = 5 * time.Second
)

// dmesgHardwarePattern matches a word that starts with one of the names:
// drivers log their functions and threads (devmm_shm_send_info_to_dev,
// oom_reaper, pcieport), so what follows the name is free, while a letter or
// digit before it is another word (input, room).
var dmesgHardwarePattern = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(?:oom|killed process|out of memory|devmm|207001|ascend|davinci|hccs|hccl|npu|xid|nvrm|gpu|rocm|kfd|amdgpu|musa|pcie|aer)`)

// Package vars for hermetic unit testing.
var (
	DiagDavinciDev = func() ([]string, error) { return filepath.Glob("/dev/davinci[0-9]*") }
	DiagLookPath   = exec.LookPath
	DiagRunCmd     = func(ctx context.Context, name string, args ...string) ([]byte, error) {
		return exec.CommandContext(ctx, name, args...).CombinedOutput()
	}
)

// ReadHardwareDmesg captures the latest bounded hardware/memory kernel log
// lines from dmesg. Returns ok=false when dmesg is absent or no matching lines
// are present.
func ReadHardwareDmesg(ctx context.Context) ([]byte, bool) {
	if _, err := DiagLookPath("dmesg"); err != nil {
		return nil, false
	}
	runCtx, cancel := context.WithTimeout(ctx, dmesgHardwareTimeout)
	defer cancel()
	out, err := DiagRunCmd(runCtx, "dmesg", "-T")
	if err != nil {
		out, err = DiagRunCmd(runCtx, "dmesg")
	}
	if err != nil {
		// The output is what dmesg said of it, such as a denied read.
		text := strings.Join(strings.Fields(string(out[:min(len(out), 400)])), " ")
		return fmt.Appendf(nil, "# dmesg unavailable: %v %s\n", err, text), true
	}
	filtered := FilterHardwareDmesg(string(out), dmesgHardwareMaxLines, dmesgHardwareMaxBytes)
	if len(filtered) == 0 {
		return nil, false
	}
	return filtered, true
}

// FilterHardwareDmesg extracts the latest hardware/memory lines up to maxLines
// and maxBytes; over a bound the oldest are left out.
func FilterHardwareDmesg(raw string, maxLines, maxBytes int) []byte {
	var matched []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimRight(line, "\r")
		if line == "" {
			continue
		}
		if dmesgHardwarePattern.MatchString(line) {
			matched = append(matched, line)
		}
	}
	if len(matched) == 0 {
		return nil
	}
	if len(matched) > maxLines {
		matched = matched[len(matched)-maxLines:]
	}
	first, size := len(matched), 0
	for first > 0 && size+len(matched[first-1])+1 <= maxBytes {
		first--
		size += len(matched[first]) + 1
	}
	if first == len(matched) {
		return nil
	}
	return []byte(strings.Join(matched[first:], "\n") + "\n")
}

func findHCCNTool() string {
	if p, err := DiagLookPath("hccn_tool"); err == nil {
		return p
	}
	for _, candidate := range []string{
		"/usr/local/Ascend/driver/tools/hccn_tool",
		"/usr/local/Ascend/driver/bin/hccn_tool",
	} {
		if p, err := DiagLookPath(candidate); err == nil {
			return p
		}
	}
	return ""
}

func discoverAscendDeviceIndexes() []int {
	paths, err := DiagDavinciDev()
	if err != nil || len(paths) == 0 {
		return nil
	}
	var ids []int
	for _, p := range paths {
		base := filepath.Base(p)
		numStr, ok := strings.CutPrefix(base, "davinci")
		if !ok || numStr == "" {
			continue
		}
		id, err := strconv.Atoi(numStr)
		if err != nil || id < 0 {
			continue
		}
		ids = append(ids, id)
	}
	sort.Ints(ids)
	return ids
}

// ReadAscendHCCNLinks collects per-NPU link and TLS status using hccn_tool on
// Ascend hosts within a short total timeout. Returns ok=false on non-Ascend
// hosts or when hccn_tool / /dev/davinci* are unavailable.
func ReadAscendHCCNLinks(ctx context.Context) ([]byte, bool) {
	tool := findHCCNTool()
	if tool == "" {
		return nil, false
	}
	ids := discoverAscendDeviceIndexes()
	if len(ids) == 0 {
		return nil, false
	}
	runCtx, cancel := context.WithTimeout(ctx, hccnLinksTotalTimeout)
	defer cancel()
	var buf bytes.Buffer
	for _, id := range ids {
		if runCtx.Err() != nil {
			fmt.Fprintf(&buf, "# timed out after device %d\n", id)
			break
		}
		idStr := strconv.Itoa(id)
		linkOut, linkErr := DiagRunCmd(runCtx, tool, "-i", idStr, "-link", "-g")
		tlsOut, tlsErr := DiagRunCmd(runCtx, tool, "-i", idStr, "-tls", "-g")
		linkText := strings.Join(strings.Fields(string(linkOut)), " ")
		if linkText == "" && linkErr != nil {
			linkText = "err=" + linkErr.Error()
		}
		tlsText := strings.Join(strings.Fields(string(tlsOut)), " ")
		if tlsText == "" && tlsErr != nil {
			tlsText = "err=" + tlsErr.Error()
		}
		fmt.Fprintf(&buf, "npu%d: link=[%s] tls=[%s]\n", id, linkText, tlsText)
	}
	return buf.Bytes(), buf.Len() > 0
}
