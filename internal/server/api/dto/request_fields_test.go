package dto

import (
	"reflect"
	"testing"

	"gpuworks.ai/gpuworks/internal/server/messages"
)

type probeRow struct {
	Path     string `json:"path"`
	ReadOnly bool   `json:"read_only,omitempty"`
}

type probe struct {
	Rows []probeRow        `json:"rows,omitempty"`
	Env  map[string]string `json:"env,omitempty"`
}

// A value read at a path inside a larger request names what it refuses from
// the request's root, with the code and params the API answers it with.
//
// go test ./internal/server/api/dto -run TestDecodeAtNamesTheRefusalFromTheRequestRoot -count=1
func TestDecodeAtNamesTheRefusalFromTheRequestRoot(t *testing.T) {
	for _, tc := range []struct {
		name, raw string
		want      RequestFieldError
		code      string
		params    map[string]any
	}{
		{"an undeclared key", `{"rows":[{"path":"/a"},{"path":"/b","readonly":true}]}`,
			RequestFieldError{Field: "deployment.overrides.rows[1].readonly", Unknown: true, Accepted: []string{"path", "read_only"}, Suggest: "deployment.overrides.rows[1].read_only"}, messages.ErrorRequestFieldUnknown,
			map[string]any{"field": "deployment.overrides.rows[1].readonly", "accepted": []string{"path", "read_only"}, "did_you_mean": "deployment.overrides.rows[1].read_only"}},
		{"a value of the wrong type", `{"env":{"FLAG":1}}`,
			RequestFieldError{Field: "deployment.overrides.env.FLAG", Expected: "string"}, messages.ErrorRequestFieldType,
			map[string]any{"field": "deployment.overrides.env.FLAG", "expected": "string"}},
		{"a field stated twice in two cases", `{"rows":[{"path":"/a","read_only":true,"READ_ONLY":false}]}`,
			RequestFieldError{Field: "deployment.overrides.rows[0].READ_ONLY", Duplicate: true}, messages.ErrorRequestFieldDuplicate,
			map[string]any{"field": "deployment.overrides.rows[0].READ_ONLY"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out probe
			field, refused, err := DecodeRequestAt([]byte(tc.raw), &out, true, "deployment.overrides")
			if err != nil || !refused || !reflect.DeepEqual(field, tc.want) {
				t.Fatalf("DecodeAt = %+v refused=%v err=%v, want %+v", field, refused, err, tc.want)
			}
			if field.Code() != tc.code || !reflect.DeepEqual(field.Params(), tc.params) || field.Message() == "" {
				t.Fatalf("answered %s %v %q, want %s %v", field.Code(), field.Params(), field.Message(), tc.code, tc.params)
			}
		})
	}
	var out probe
	if field, refused, err := DecodeRequestAt([]byte(`{"rows":[{"path":"/a","read_only":true}],"env":{"A":"1"}}`), &out, true, "deployment.overrides"); refused || err != nil ||
		len(out.Rows) != 1 || !out.Rows[0].ReadOnly || out.Env["A"] != "1" {
		t.Fatalf("a declared value = %+v %+v refused=%v err=%v", out, field, refused, err)
	}
}

func TestClosestJSONNameSuggestsWhatAnUnknownKeyMeant(t *testing.T) {
	accepted := []string{"engine", "model_id", "name", "replicas", "template_id", "template_spec_name", "template_spec_source"}
	for key, want := range map[string]string{
		"spec_name": "template_spec_name", // a whole-word suffix: the assistant's real mistake
		"repilcas":  "replicas",           // a slip of the fingers
		"modelid":   "model_id",
		"template":  "",         // a prefix of three keys: no single meaning
		"gpu_count": "",         // nothing close
		"Replicas":  "replicas", // keys match case-insensitively, as decoding does
	} {
		if got := closestJSONName(key, accepted); got != want {
			t.Errorf("%q: %q, want %q", key, got, want)
		}
	}
}
