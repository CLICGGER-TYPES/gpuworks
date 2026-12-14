package main

import (
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// releaseLine is one release line, vYY.M (docs/dev/release.md#版本号): M is
// the line's sequence number in year YY, which starts at the month of the
// year's first cut and may exceed 12 (ADR 0122, revision of 2026-12-11).
type releaseLine struct{ year, seq int }

func (l releaseLine) String() string { return fmt.Sprintf("v%d.%d", l.year, l.seq) }

func (l releaseLine) less(o releaseLine) bool {
	if l.year != o.year {
		return l.year < o.year
	}
	return l.seq < o.seq
}

// lineText is a release line as the registry and the markers write it: two
// digits of year, then a sequence number of at least 1 without a leading
// zero. lineSeq is the same sequence number, for the marker grammar.
const lineSeq = `[1-9][0-9]*`

var lineText = regexp.MustCompile(`^v([0-9]{2})\.(` + lineSeq + `)$`)

func parseLine(s string) (releaseLine, bool) {
	m := lineText.FindStringSubmatch(s)
	if m == nil {
		return releaseLine{}, false
	}
	year, _ := strconv.Atoi(m[1])
	seq, err := strconv.Atoi(m[2])
	if err != nil {
		return releaseLine{}, false // more digits than an int holds
	}
	return releaseLine{year, seq}, true
}

// buildingNext is the building value on master: the next line, not yet cut.
const buildingNext = "next"

// registry is scripts/release-lines.txt: the release lines cut so far and the
// line this tree builds (ADR 0122 decision 1).
type registry struct {
	lines    []releaseLine
	building string // buildingNext or a registered line's text
	raw      []byte // the file as read, before parseRegistry
}

// problem is one failure the check reports.
type problem struct {
	file string
	line int
	text string
	why  string
}

func (p problem) String() string {
	var b strings.Builder
	b.WriteString(p.file)
	if p.line > 0 {
		fmt.Fprintf(&b, ":%d", p.line)
	}
	if p.text != "" {
		fmt.Fprintf(&b, ": %q", p.text)
	}
	b.WriteString(": ")
	b.WriteString(p.why)
	return b.String()
}

// parseRegistry reads the registry. Blank lines and lines starting with "#"
// are comments; every other line is a release line or the one building line.
func parseRegistry(name string, data []byte) (registry, []problem) {
	var reg registry
	var problems []problem
	seen := map[releaseLine]int{}
	buildingAt := 0
	for i, raw := range strings.Split(string(data), "\n") {
		n := i + 1
		text := strings.TrimSpace(raw)
		switch {
		case text == "" || strings.HasPrefix(text, "#"):
			continue
		case strings.HasPrefix(text, "building:"):
			if buildingAt != 0 {
				problems = append(problems, problem{name, n, text, fmt.Sprintf("a second building line (the first is on line %d); keep exactly one", buildingAt)})
				continue
			}
			buildingAt = n
			reg.building = strings.TrimSpace(strings.TrimPrefix(text, "building:"))
		default:
			l, ok := parseLine(text)
			if !ok {
				problems = append(problems, problem{name, n, text, "not a release line: write vYY.M (two-digit year, then the line's sequence number in that year, 1 or more without a leading zero) or `building: <line>`"})
				continue
			}
			if first, dup := seen[l]; dup {
				problems = append(problems, problem{name, n, text, fmt.Sprintf("%s is already registered on line %d", l, first)})
				continue
			}
			seen[l] = n
			reg.lines = append(reg.lines, l)
		}
	}
	switch {
	case buildingAt == 0:
		problems = append(problems, problem{name, 0, "", "no building line: add `building: next` on master, or `building: vYY.M` on release/YY.M; the window is not computed without it"})
	case reg.building == buildingNext:
	default:
		l, ok := parseLine(reg.building)
		if !ok || seen[l] == 0 {
			problems = append(problems, problem{name, buildingAt, "building: " + reg.building, "building must be `next` or a registered release line"})
			reg.building = ""
		}
	}
	return reg, problems
}

func (r registry) registered(l releaseLine) bool {
	for _, x := range r.lines {
		if x == l {
			return true
		}
	}
	return false
}

func (r registry) sorted() []releaseLine {
	s := append([]releaseLine(nil), r.lines...)
	sort.Slice(s, func(i, j int) bool { return s[i].less(s[j]) })
	return s
}

// oldest is W, the oldest line of the support window (ADR 0122 decision 2):
// N and the two registered lines older than N, where N is the line this tree
// builds. On master N is the next line, so the two are the newest registered
// ones. With fewer than two older lines, W is the oldest registered line. ok
// is false when there is no window: no registered line or no valid building.
func (r registry) oldest() (releaseLine, bool) {
	if r.building == "" || len(r.lines) == 0 {
		return releaseLine{}, false
	}
	all := r.sorted()
	older := all
	if r.building != buildingNext {
		n, _ := parseLine(r.building)
		older = nil
		for _, l := range all {
			if l.less(n) {
				older = append(older, l)
			}
		}
	}
	switch len(older) {
	case 0:
		return all[0], true
	case 1:
		return older[0], true
	}
	return older[len(older)-2], true
}

// window describes the window for a message: the building line and the
// registered lines in it, newest first.
func (r registry) window() string {
	w, ok := r.oldest()
	if !ok {
		return "none"
	}
	parts := []string{"building " + r.building}
	all := r.sorted()
	for i := len(all) - 1; i >= 0; i-- {
		l := all[i]
		if l.less(w) {
			break
		}
		if r.building != buildingNext {
			if n, _ := parseLine(r.building); !l.less(n) {
				continue
			}
		}
		parts = append(parts, l.String())
	}
	return strings.Join(parts, ", ")
}

// with is the registry after registering l, for -preview.
func (r registry) with(l releaseLine) registry {
	if r.registered(l) {
		return r
	}
	next := r
	next.lines = append(append([]releaseLine(nil), r.lines...), l)
	return next
}
