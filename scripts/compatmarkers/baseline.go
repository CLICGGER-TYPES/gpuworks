package main

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
)

// git runs git in root and returns its standard output.
func git(root string, args ...string) ([]byte, error) {
	cmd := exec.Command("git", append([]string{"-C", root}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
	}
	return out, nil
}

// resolveBaseline is the commit the lists are compared with, as
// scripts/check_architecture.sh finds it: GPUWORKS_ARCH_BASELINE when CI
// names the merge request's base commit and the checkout holds it, else, of
// the merge bases with every remote's master, the one nearest to HEAD (origin
// may be a fork or another host). ok is false when neither is reachable
// (a shallow clone, no remote master that shares history with HEAD).
func resolveBaseline(root, named string) (string, bool) {
	if named != "" {
		if _, err := git(root, "cat-file", "-e", named+"^{commit}"); err == nil {
			return named, true
		}
	}
	refs, err := git(root, "for-each-ref", "--format=%(refname)", "refs/remotes/*/master")
	if err != nil {
		return "", false
	}
	nearest := ""
	for _, ref := range strings.Fields(string(refs)) {
		out, err := git(root, "merge-base", "HEAD", ref)
		if err != nil {
			continue
		}
		base := strings.TrimSpace(string(out))
		if nearest != "" {
			if _, err := git(root, "merge-base", "--is-ancestor", nearest, base); err != nil {
				continue
			}
		}
		nearest = base
	}
	return nearest, nearest != ""
}

// fileAt is a file's content at a commit; ok is false when the commit does
// not have it.
func fileAt(root, commit, path string) ([]byte, bool) {
	out, err := git(root, "show", commit+":"+path)
	if err != nil {
		return nil, false
	}
	return out, true
}

// compareSites fails every line the baseline lists that this tree dropped
// while the declaration is still here: a line goes only with its code.
func compareSites(root string, base, current []site) []problem {
	kept := map[string]bool{}
	for _, s := range current {
		kept[s.key()] = true
	}
	var problems []problem
	for _, s := range base {
		if kept[s.key()] {
			continue
		}
		_, found, err := findDecl(root, s)
		if err != nil || found {
			problems = append(problems, problem{sitesFile, 0, s.key(), "removed from the list while the declaration still exists: remove the code in the same change, or restore the line (dropping a line for code that stays is a rule change)"})
		}
	}
	return problems
}

// compareRegistry fails a registry that dropped or changed a registered line,
// or moved building other than from next to a registered line.
func compareRegistry(base, current registry, currentExists bool) []problem {
	if !currentExists {
		return []problem{{linesFile, 0, "", "the baseline has this file and this tree deleted it; release lines are append-only"}}
	}
	var problems []problem
	for _, l := range base.lines {
		if !current.registered(l) {
			problems = append(problems, problem{linesFile, 0, l.String(), "registered at the baseline and missing here; release lines are append-only"})
		}
	}
	switch {
	case base.building == current.building:
	case base.building == buildingNext && current.building != "" && current.building != buildingNext:
		// The first commit of release/YY.M names its line.
	default:
		problems = append(problems, problem{linesFile, 0, "building: " + current.building, fmt.Sprintf("building was %q at the baseline; it may only change from next to a registered line, when a release branch is cut", base.building)})
	}
	return problems
}
