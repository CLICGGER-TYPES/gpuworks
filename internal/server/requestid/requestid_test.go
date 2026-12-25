package requestid

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"testing"
)

var form = regexp.MustCompile(`^r[0-9a-f]{8}-[1-9][0-9]*$`)

const childEnv = "GPUWORKS_TEST_PRINT_REQUEST_IDS"

// The ids of two starts of a process differ, though both count from 1.
func TestTwoProcessStartsShareNoID(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		_, _ = os.Stdout.WriteString("ids: " + Next() + " " + Next() + "\n")
		return
	}
	seen := map[string]bool{}
	for range 2 {
		cmd := exec.Command(os.Args[0], "-test.run=^TestTwoProcessStartsShareNoID$")
		cmd.Env = append(os.Environ(), childEnv+"=1")
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		line, _, _ := strings.Cut(string(out), "\n")
		ids := strings.Fields(strings.TrimPrefix(line, "ids: "))
		if len(ids) != 2 || !strings.HasSuffix(ids[0], "-1") || !strings.HasSuffix(ids[1], "-2") {
			t.Fatalf("a process printed %q", out)
		}
		for _, id := range ids {
			if !form.MatchString(id) || seen[id] {
				t.Errorf("id %q is malformed or was given before", id)
			}
			seen[id] = true
		}
	}
}

func TestIDsOfOneSourceAreDistinct(t *testing.T) {
	s := NewSource()
	var mu sync.Mutex
	seen := map[string]bool{}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 200 {
				id := s.Next()
				mu.Lock()
				if seen[id] || !form.MatchString(id) {
					t.Errorf("id %q is malformed or repeats", id)
				}
				seen[id] = true
				mu.Unlock()
			}
		})
	}
	wg.Wait()
}
