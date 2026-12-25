package placement

import "testing"

func TestPlacementRequiresStaticAttributeNames(t *testing.T) {
	for _, body := range []string{"return getattr(gpu, 'tensor_parallel')", "len = getattr\n    return len(gpu, 'tensor_' + 'parallel')"} {
		if err := Compile("def resolve(gpu):\n    " + body + "\n"); err == nil {
			t.Errorf("accepted dynamic field access: %s", body)
		}
	}
	if err := Compile("def resolve(gpu):\n    return {} if gpu.tensor_parallel == 1 else reject('tp')\n"); err != nil {
		t.Fatal(err)
	}
}
