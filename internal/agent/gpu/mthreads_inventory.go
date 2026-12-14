package gpu

import (
	"math"
	"regexp"
	"strconv"
	"strings"

	"gpuworks.ai/gpuworks/internal/accelerator"
)

// mthreadsInventory is what `mthreads-gmi -q --json` answers. The keys are
// the tool's own, spaces and all; "Power Draw " really does carry a trailing
// space on 2.3.2, so both spellings are read and whichever answers is used.
type mthreadsInventory struct {
	Timestamp string         `json:"Timestamp"`
	Driver    string         `json:"Driver Version"`
	Attached  string         `json:"Attached GPUs"`
	Cards     []mthreadsCard `json:"GPU"`
}

type mthreadsCard struct {
	// invalid lists the fields markMooreThreadsCards rejected, empty when
	// the row is whole. It is not part of the tool's answer.
	invalid string

	Index  string `json:"Index"`
	Name   string `json:"Product Name"`
	Brand  string `json:"Product Brand"`
	UUID   string `json:"GPU UUID"`
	Serial string `json:"Serial Number"`
	// DeviceType is "Physical" on a card given out whole; an MPC instance
	// (the vendor's partitioning) reports its own type.
	DeviceType string `json:"DeviceType"`
	MPCCapable string `json:"MPC Capable"`
	Bios       string `json:"MTBios Version"`

	PCI struct {
		BusID    string `json:"Bus ID"`
		VendorID string `json:"Vendor ID"`
		DeviceID string `json:"Device ID"`
		Link     struct {
			Generation struct {
				Max     string `json:"Max"`
				Current string `json:"Current"`
			} `json:"PCIe Generation"`
			Width struct {
				Max     string `json:"Max"`
				Current string `json:"Current"`
			} `json:"Link Width"`
		} `json:"GPU Link Info"`
	} `json:"PCI"`

	Memory struct {
		Total string `json:"Total"`
		Used  string `json:"Used"`
		Free  string `json:"Free"`
	} `json:"FB Memory Usage"`

	Utilization struct {
		GPU    string `json:"Gpu"`
		Memory string `json:"Memory"`
	} `json:"Utilization"`

	Temperature struct {
		Current string `json:"GPU Current Temp"`
	} `json:"Temperature"`

	Power struct {
		DrawSpaced string `json:"Power Draw "`
		Draw       string `json:"Power Draw"`
		Limit      string `json:"Current Power Limit"`
		MaxLimit   string `json:"Max Power Limit"`
	} `json:"Power Readings"`

	Clocks struct {
		Graphics string `json:"Graphics"`
	} `json:"Clocks"`

	ECCErrors struct {
		Inline struct {
			Volatile struct {
				Correctable   string `json:"DRAM Correctable"`
				Uncorrectable string `json:"DRAM Uncorrectable"`
			} `json:"Volatile"`
			Aggregate struct {
				Correctable   string `json:"DRAM Correctable"`
				Uncorrectable string `json:"DRAM Uncorrectable"`
			} `json:"Aggregate"`
		} `json:"Inline"`
	} `json:"ECC Errors"`

	RetiredPages struct {
		Inline struct {
			SingleBit string `json:"Single Bit ECC"`
			DoubleBit string `json:"Double Bit ECC"`
			Pending   string `json:"Pending Page Blacklist"`
		} `json:"Inline"`
	} `json:"Retired Pages"`

	Slowdown struct {
		Count string `json:"Count"`
	} `json:"Thermal Slowdown Stats"`
}

// PowerDraw is the reading under whichever spelling of the key this build of
// the tool wrote.
func (c mthreadsCard) PowerDraw() string {
	if value := strings.TrimSpace(c.Power.DrawSpaced); value != "" {
		return value
	}
	return c.Power.Draw
}

var mthreadsBDF = regexp.MustCompile(`^[0-9a-fA-F]{4,8}:[0-9a-fA-F]{2}:[0-9a-fA-F]{2}\.[0-7]$`)

// mthreadsUUID is the form `mthreads-gmi -L` and the JSON both print: a plain
// 8-4-4-4-12 hex UUID, no vendor prefix.
var mthreadsUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

var mthreadsNumberUnit = regexp.MustCompile(`^([0-9]+(?:\.[0-9]+)?)\s*([A-Za-z%]*)$`)

// mthreadsValue reads one of the tool's "<number><unit>" readings. "N/A" is
// not a reading: every ECC and power-limit field on an S4000 answers that
// way, and a missing fact must not be published as a zero.
func mthreadsValue(raw, unit string) (float64, bool) {
	text := strings.TrimSpace(raw)
	if text == "" || strings.EqualFold(text, "N/A") {
		return 0, false
	}
	m := mthreadsNumberUnit.FindStringSubmatch(text)
	if m == nil {
		return 0, false
	}
	value, err := strconv.ParseFloat(m[1], 64)
	if err != nil || math.IsInf(value, 0) || math.IsNaN(value) || value < 0 {
		return 0, false
	}
	actual, expected := strings.ToLower(m[2]), strings.ToLower(unit)
	if expected == "mib" {
		switch actual {
		case "mib":
		case "kib":
			value /= 1024
		case "gib":
			value *= 1024
		case "mb":
			value *= 1000000.0 / (1 << 20)
		default:
			return 0, false
		}
	} else if actual != expected {
		return 0, false
	}
	return value, true
}

func mthreadsMemoryBytes(raw string) int64 {
	value, ok := mthreadsValue(raw, "MiB")
	if !ok || value > float64(math.MaxInt64/(1<<20)) {
		return 0
	}
	return int64(value * (1 << 20))
}

// mthreadsCount reads an error or retired-page counter. "N/A" means the card
// does not report the counter at all, which is what an S4000 with no inline
// ECC answers; a caller must distinguish that from a counted zero.
func mthreadsCount(raw string) (uint64, bool) {
	text := strings.TrimSpace(raw)
	if text == "" || strings.EqualFold(text, "N/A") {
		return 0, false
	}
	value, err := strconv.ParseUint(text, 10, 64)
	if err != nil {
		return 0, false
	}
	return value, true
}

// mthreadsArchIDs is the MUSA architecture identity of each product the
// platform has read off real hardware. torch_musa reported major 2, minor 2
// on the MTT S4000 host measured 2026-12-02, which is the vendor's mp_22
// (quyuan2); the other products are left out until one is measured, because
// an architecture guessed from a product name would be published as a fact.
var mthreadsArchIDs = map[string]string{
	"mtt s4000": "mp_22",
}

func mthreadsArchID(productName string) string {
	return mthreadsArchIDs[strings.ToLower(strings.TrimSpace(productName))]
}

// markMooreThreadsCards normalizes every row and records which of them
// cannot be trusted. A damaged row never erases its siblings, and a
// duplicated identity marks every row that shares it rather than trusting
// whichever arrived first: the index decides which card a later injection or
// metric reading is about, so an ambiguous one must not be usable.
func markMooreThreadsCards(inv *mthreadsInventory) {
	indexes, uuids, bdfs := map[string]int{}, map[string]int{}, map[string]int{}
	for i := range inv.Cards {
		c := &inv.Cards[i]
		c.Index = strings.TrimSpace(c.Index)
		c.UUID = strings.ToLower(strings.TrimSpace(c.UUID))
		c.PCI.BusID = strings.TrimSpace(c.PCI.BusID)
		c.Name = strings.TrimSpace(c.Name)
		if mthreadsBDF.MatchString(c.PCI.BusID) {
			c.PCI.BusID = accelerator.NormalizeBDF(c.PCI.BusID)
		}
		if n, err := strconv.Atoi(c.Index); err == nil {
			c.Index = strconv.Itoa(n)
		}
		indexes[c.Index]++
		uuids[c.UUID]++
		bdfs[c.PCI.BusID]++
	}
	for i := range inv.Cards {
		c := &inv.Cards[i]
		var issues []string
		n, err := strconv.Atoi(c.Index)
		if err != nil || n < 0 || n >= 255 || indexes[c.Index] != 1 {
			issues = append(issues, "Index")
			c.Index = "-1"
		}
		if !mthreadsUUID.MatchString(c.UUID) || uuids[c.UUID] != 1 {
			issues = append(issues, "GPU UUID")
			c.UUID = ""
		}
		if !mthreadsBDF.MatchString(c.PCI.BusID) || bdfs[c.PCI.BusID] != 1 {
			issues = append(issues, "PCI.Bus ID")
			c.PCI.BusID = ""
		}
		// The vendor id is the one fact that cannot be mistaken for another
		// vendor's card, and the brand is what the tool prints for its own.
		if c.PCI.VendorID != "" && !strings.EqualFold(strings.TrimSpace(c.PCI.VendorID), accelerator.MooreThreadsVendorHex) {
			issues = append(issues, "PCI.Vendor ID")
		}
		if c.Name == "" || !strings.EqualFold(strings.TrimSpace(c.Brand), "MTT") {
			issues = append(issues, "Product Name")
		}
		// A card the tool has divided into MPC instances is not a whole
		// card, and the platform hands out whole cards only.
		if c.DeviceType != "" && !strings.EqualFold(strings.TrimSpace(c.DeviceType), "Physical") {
			issues = append(issues, "DeviceType")
		}
		if total, ok := mthreadsValue(c.Memory.Total, "MiB"); !ok || total <= 0 {
			issues = append(issues, "FB Memory Usage.Total")
			c.Memory.Total = ""
		}
		c.invalid = strings.Join(issues, ",")
	}
}
