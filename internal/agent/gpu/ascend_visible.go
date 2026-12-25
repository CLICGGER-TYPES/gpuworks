package gpu

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Rootless containers retain the host's DSMI inventory. Physical device IDs
// can be sparse or remapped (for example by VM passthrough), so ACL must use
// the logical IDs reported by the driver, not a compact container ordinal.
// The result lists them in ascending order, whatever order indexes is in.
func (p *AscendProber) mappingInfo(ctx context.Context) (string, error) {
	p.infoMu.Lock()
	defer p.infoMu.Unlock()
	ttl := p.infoTTL
	if ttl <= 0 {
		ttl = ascendInfoCacheTTL
	}
	if p.mappingErr != nil {
		ttl = p.infoFailureTTL
		if ttl <= 0 {
			ttl = ascendInfoFailureTTL
		}
	}
	if !p.mappingAt.IsZero() && time.Since(p.mappingAt) < ttl {
		return p.mappingOut, p.mappingErr
	}
	out, err := p.command(ctx, "info", "-m")
	p.mappingOut, p.mappingErr, p.mappingAt = out, err, time.Now()
	return out, err
}

func (p *AscendProber) rootlessVisibleDevices(indexes []int) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	chips, err := p.chips(ctx)
	if err != nil {
		return "", fmt.Errorf("read Ascend physical devices: %w", err)
	}
	physical := map[int][2]int{}
	for _, chip := range chips {
		physical[chip.gpu.Index] = [2]int{chip.npu, chip.chip}
	}
	out, err := p.mappingInfo(ctx)
	if err != nil {
		return "", fmt.Errorf("read Ascend logical device mapping: %w", err)
	}
	mapping, err := parseAscendLogicalMapping(out)
	if err != nil {
		return "", err
	}
	visible := make([]int, 0, len(indexes))
	seen := map[int]bool{}
	for _, index := range indexes {
		address, ok := physical[index]
		if !ok {
			return "", fmt.Errorf("Ascend physical device %d is absent from the driver inventory", index)
		}
		logical, ok := mapping[address]
		if !ok {
			return "", fmt.Errorf("Ascend physical device %d has no logical device mapping", index)
		}
		if seen[logical] {
			return "", fmt.Errorf("Ascend logical device %d maps to multiple selected devices", logical)
		}
		seen[logical] = true
		visible = append(visible, logical)
	}
	// The ACL runtime refuses a list that is not ascending (EE2002), and the
	// driver's logical IDs need not follow the physical order the cards were
	// selected in. The variable only names the set of dies; the process
	// numbers them 0..N-1 in this order.
	sort.Ints(visible)
	ids := make([]string, len(visible))
	for i, logical := range visible {
		ids[i] = strconv.Itoa(logical)
	}
	return strings.Join(ids, ","), nil
}

var (
	npuMappingHeaderSplitRE = regexp.MustCompile(`\t+|\s{2,}`)
	npuMappingHeaderTokenRE = regexp.MustCompile(`(?i)\b(?:NPU ID|Slot ID|Chip Logic ID|Chip Phy-ID|Chip ID|Chip Name)\b`)
)

// splitNPUMappingHeader splits an `npu-smi info -m` header line into column
// labels. Real npu-smi pads columns with multiple spaces or tabs, so splitting
// on `\t+|\s{2,}` preserves any unfamiliar column's index; if a chunk merges
// two or more known headers separated by a single space (for example
// "Chip ID Chip Logic ID" or "Chip Phy-ID Chip Name"), that chunk is expanded
// into its known header tokens in order so column indexes stay aligned.
func splitNPUMappingHeader(line string) []string {
	raw := npuMappingHeaderSplitRE.Split(strings.TrimSpace(line), -1)
	cols := make([]string, 0, len(raw))
	for _, chunk := range raw {
		chunk = strings.TrimSpace(chunk)
		if chunk == "" {
			continue
		}
		if tokens := npuMappingHeaderTokenRE.FindAllString(chunk, -1); len(tokens) > 1 {
			cols = append(cols, tokens...)
			continue
		}
		cols = append(cols, chunk)
	}
	return cols
}

func parseAscendLogicalMapping(out string) (map[[2]int]int, error) {
	logical, _, err := parseAscendMapping(out)
	return logical, err
}

func parseAscendMapping(out string) (logical, phy map[[2]int]int, err error) {
	lines := strings.Split(out, "\n")
	headerLine := -1
	npuIdx, slotIdx, chipIdx, logicIdx, phyIdx, nameIdx := -1, -1, -1, -1, -1, -1
	for i, line := range lines {
		if !strings.Contains(line, "NPU ID") {
			continue
		}
		cols := splitNPUMappingHeader(line)
		nIdx, sIdx, cIdx, lIdx, pIdx, nmIdx := -1, -1, -1, -1, -1, -1
		for idx, rawCol := range cols {
			col := strings.ToLower(strings.TrimSpace(rawCol))
			switch col {
			case "npu id":
				nIdx = idx
			case "slot id":
				sIdx = idx
			case "chip id":
				cIdx = idx
			case "chip logic id":
				lIdx = idx
			case "chip phy-id":
				pIdx = idx
			case "chip name":
				nmIdx = idx
			}
		}
		// Accept either a header with an explicit Chip Logic ID (910B/910C) or
		// the Ascend 950 header shape (NPU ID, Slot ID, Chip ID, Chip Phy-ID,
		// Chip Name) which omits Chip Logic ID. Any other header missing
		// Chip Logic ID is rejected rather than guessing logical IDs.
		hasExplicitLogic := nIdx >= 0 && lIdx >= 0
		is950Shape := nIdx >= 0 && sIdx >= 0 && cIdx >= 0 && pIdx >= 0
		if hasExplicitLogic || is950Shape {
			headerLine = i
			npuIdx, slotIdx, chipIdx, logicIdx, phyIdx, nameIdx = nIdx, sIdx, cIdx, lIdx, pIdx, nmIdx
			break
		}
	}
	if headerLine < 0 {
		return nil, nil, fmt.Errorf("Ascend logical device mapping has no recognized header")
	}
	minFields := max(npuIdx, slotIdx, chipIdx, logicIdx, phyIdx) + 1
	logical = map[[2]int]int{}
	phy = map[[2]int]int{}
	for _, line := range lines[headerLine+1:] {
		fields := strings.Fields(line)
		if len(fields) < minFields {
			continue
		}
		npu, err := strconv.Atoi(fields[npuIdx])
		if err != nil || npu < 0 {
			continue
		}
		chip := 0
		if chipIdx >= 0 {
			chip, err = strconv.Atoi(fields[chipIdx])
			if err != nil || chip < 0 {
				continue
			}
		}
		var logicVal int
		if logicIdx >= 0 {
			if fields[logicIdx] == "-" {
				continue
			}
			logicVal, err = strconv.Atoi(fields[logicIdx])
			if err != nil || logicVal < 0 {
				continue
			}
		} else {
			// Ascend 950 (950DT 25.6.rc3.1 and 950PR 25.7.rc1.10) omits
			// Chip Logic ID and uses NPU ID as the ACL logical device ID
			// while Chip Phy-ID names the physical /dev/davinciN node
			// (equal on bare metal, distinct on partial passthrough).
			// Skip MCU rows marked with "-" in Chip Phy-ID.
			if phyIdx >= 0 && fields[phyIdx] == "-" {
				continue
			}
			if nameIdx >= 0 && nameIdx < len(fields) && strings.EqualFold(fields[nameIdx], "mcu") {
				continue
			}
			logicVal = npu
		}
		key := [2]int{npu, chip}
		if previous, ok := logical[key]; ok && previous != logicVal {
			return nil, nil, fmt.Errorf("Ascend NPU %d chip %d has conflicting logical device mappings", npu, chip)
		}
		logical[key] = logicVal
		if phyIdx >= 0 && fields[phyIdx] != "-" {
			if phyVal, perr := strconv.Atoi(fields[phyIdx]); perr == nil && phyVal >= 0 {
				if previous, ok := phy[key]; ok && previous != phyVal {
					return nil, nil, fmt.Errorf("Ascend NPU %d chip %d has conflicting physical device mappings", npu, chip)
				}
				phy[key] = phyVal
			}
		}
	}
	return logical, phy, nil
}
