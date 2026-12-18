package gpu

import (
	"context"
	"strconv"
	"strings"
)

// ComputeProcesses lists the processes npu-smi shows on each chip. They come
// from the same `npu-smi info` the probe already read (AscendProber.info
// caches it), so knowing who uses a chip costs no further call into a driver
// that may be slow.
func (p *AscendProber) ComputeProcesses(ctx context.Context) ([]ComputeProcess, error) {
	out, err := p.info(ctx)
	if err != nil {
		return nil, err
	}
	return parseAscendProcesses(out), nil
}

// parseAscendProcesses reads the process table that follows the card table
// of `npu-smi info`:
//
//	| NPU     Chip   | Process id | Process name | Process memory(MB) | Process id in container |
//	| 2       0      | 41234      | python3      | 30215              | 87                      |
//	| No running processes found in NPU 1                                                    |
//
// A row names its chip the way the card table does (NPU id, chip id), so the
// chip's Bus-Id is taken from there. The process id is the host's, which is
// the one a container's engine is known by too; the last column, present on
// newer releases, is the id inside the container and is not used.
func parseAscendProcesses(out string) []ComputeProcess {
	type chipKey struct{ npu, chip int }
	bdf := map[chipKey]string{}
	index := map[chipKey]int{}
	for _, c := range parseAscendChips(out) {
		key := chipKey{c.npu, c.chip}
		bdf[key] = c.gpu.PCIeBDF
		index[key] = c.gpu.Index
	}
	var procs []ComputeProcess
	inTable := false
	hasChipCol := true
	for _, line := range strings.Split(out, "\n") {
		if strings.Contains(line, "Process id") {
			inTable = true
			cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
			hasChipCol = len(cells) > 0 && strings.Contains(strings.ToLower(cells[0]), "chip")
			continue
		}
		if !inTable || !strings.HasPrefix(strings.TrimSpace(line), "|") {
			continue
		}
		cells := strings.Split(strings.Trim(strings.TrimSpace(line), "|"), "|")
		if len(cells) < 3 {
			continue
		}
		ids := strings.Fields(cells[0])
		var npu, chip int
		var errNPU, errChip error
		if hasChipCol {
			if len(ids) < 2 {
				continue
			}
			npu, errNPU = strconv.Atoi(ids[0])
			chip, errChip = strconv.Atoi(ids[1])
		} else {
			if len(ids) < 1 {
				continue
			}
			npu, errNPU = strconv.Atoi(ids[0])
		}
		pid, errPID := strconv.Atoi(strings.TrimSpace(cells[1]))
		if errNPU != nil || errChip != nil || errPID != nil {
			continue
		}
		key := chipKey{npu, chip}
		address, ok := bdf[key]
		if !ok {
			// A chip the card table does not list cannot be matched to a
			// card, and guessing one would mark the wrong card busy.
			continue
		}
		proc := ComputeProcess{PID: pid, Name: strings.TrimSpace(cells[2]), PCIeBDF: address}
		if address == "" {
			// A UB-attached chip prints Bus-Id "NA"; its npu-smi process
			// row still names the NPU, which is the card's device index.
			// Carry it so the occupancy path can match the process to the
			// card instead of leaving every holder unaccounted for.
			if cardIndex, ok := index[key]; ok {
				proc.CardIndex, proc.HasCardIndex = cardIndex, true
			}
		}
		if len(cells) > 3 {
			if mb, err := strconv.ParseInt(strings.TrimSpace(cells[3]), 10, 64); err == nil && mb > 0 {
				proc.MemoryBytes = mb << 20
			}
		}
		procs = append(procs, proc)
	}
	return procs
}
