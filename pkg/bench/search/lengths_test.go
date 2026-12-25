package search

import (
	"testing"

	benchmeta "gpuworks.ai/gpuworks/pkg/bench"
)

func TestLengthDefaultsKeepProductDefaultsAndExplicitDimensions(t *testing.T) {
	for _, tc := range []struct {
		name, raw     string
		input, output int
		want          Point
	}{
		{"omitted", `{}`, 0, 0, Point{Concurrency: 1, ISL: benchmeta.DefaultInputTokens, OSL: benchmeta.DefaultOutputTokens}},
		{"dataset", `{}`, 8, 4, Point{Concurrency: 1, ISL: 8, OSL: 4}},
		{"explicit", `{"isl":[16],"osl":[3]}`, 8, 4, Point{Concurrency: 1, ISL: 16, OSL: 3}},
		{"partial", `{"isl":[16]}`, 8, 4, Point{Concurrency: 1, ISL: 16, OSL: 4}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := mustDoc(t, tc.raw).WithLengthDefaults(tc.input, tc.output)
			points, err := doc.Expand()
			if err != nil || len(points) != 1 || points[0] != tc.want {
				t.Fatalf("points=%v err=%v want=%v", points, err, tc.want)
			}
		})
	}
}
