package benchexec

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"gpuworks.ai/gpuworks/pkg/bench/loadgen"
)

func TestBenchmarkDetailConcurrentAddsProduceValidJSONL(t *testing.T) {
	root := t.TempDir()
	detail, err := NewDetailWriter(root, 7, 1, true, 1)
	if err != nil {
		t.Fatal(err)
	}
	const records = 64
	var wg sync.WaitGroup
	for i := 0; i < records; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			detail.Add(loadgen.Result{Text: "ok"})
		}()
	}
	wg.Wait()
	name, err := detail.Close()
	if err != nil {
		t.Fatal(err)
	}
	// Published under its content digest, after the staging file (ADR 0118);
	// Close answers the name the point references (decision 12).
	path := filepath.Join(root, name)
	digest, err := fileSHA256(path)
	if err != nil || name != "run-7-point-1-"+digest+".jsonl.gz" {
		t.Fatalf("name=%q digest=%q err=%v", name, digest, err)
	}
	if _, err := os.Stat(DetailStagingPath(root, 7, 1)); !os.IsNotExist(err) {
		t.Fatalf("staging left after publishing: %v", err)
	}
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	scanner := bufio.NewScanner(gz)
	count := 0
	for scanner.Scan() {
		var record map[string]any
		if err := json.Unmarshal(scanner.Bytes(), &record); err != nil {
			t.Fatalf("line %d: %v", count, err)
		}
		count++
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if count != records {
		t.Fatalf("records=%d want=%d", count, records)
	}
}

func TestBenchmarkDetailCapRetainsValidTruncatedGzip(t *testing.T) {
	dir := t.TempDir()
	d, err := NewDetailWriter(dir, 17, 1, true, 1)
	if err != nil {
		t.Fatal(err)
	}
	d.cw.max = 32
	d.Add(loadgen.Result{Text: strings.Repeat("x", 4096)})
	name, err := d.Close()
	if err != nil || name == "" {
		t.Fatalf("name=%q err=%v", name, err)
	}
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	scanner := bufio.NewScanner(gz)
	var lines []string
	for scanner.Scan() {
		lines = append(lines, scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		t.Fatal(err)
	}
	if len(lines) != 1 || lines[0] != `{"truncated":true}` {
		t.Fatalf("lines=%q", lines)
	}
}
