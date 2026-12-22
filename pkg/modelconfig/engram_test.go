package modelconfig

import (
	"strings"
	"testing"
)

// The figure is the size of the four embed.weight and embed.scale tensors in
// the published checkpoint of DeepSeek-V4.1-Flash, read from its headers.
func TestEngramTableBytesMatchesTheCheckpoint(t *testing.T) {
	for name, tc := range map[string]struct {
		config string
		want   int64
	}{
		"nested":          {`{"model_type":"deepseek_v41","text_config":{"hidden_size":5120,"num_hidden_layers":40,"engram_num_embeddings":[384006168,384016682],"engram_head_dim":256}}`, 202_758_032_400},
		"flat":            {`{"hidden_size":5120,"num_hidden_layers":40,"engram_num_embeddings":[384006168,384016682],"engram_head_dim":256}`, 202_758_032_400},
		"no row width":    {`{"hidden_size":5120,"engram_num_embeddings":[384006168]}`, 0},
		"unreadable rows": {`{"hidden_size":5120,"engram_num_embeddings":[384006168,"x"],"engram_head_dim":256}`, 0},
		"empty layer":     {`{"hidden_size":5120,"engram_num_embeddings":[384006168,0],"engram_head_dim":256}`, 0},
		"no engram":       {`{"hidden_size":5120}`, 0},
	} {
		cfg, err := Parse(strings.NewReader(tc.config))
		if err != nil {
			t.Fatal(err)
		}
		if got := cfg.EngramTableBytes(); got != tc.want {
			t.Errorf("%s: %d, want %d", name, got, tc.want)
		}
	}
	if (*Config)(nil).EngramTableBytes() != 0 {
		t.Error("no config has no tables")
	}
}
