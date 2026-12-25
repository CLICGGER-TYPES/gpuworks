package inferenceapi

import "testing"

func TestHealthCheckOperation(t *testing.T) {
	for name, tc := range map[string]struct {
		ops  []Operation
		want string
	}{
		"chat":                 {[]Operation{{Type: OperationEmbeddings, Endpoint: "/v1/embeddings"}, {Type: OperationChat, Endpoint: "/v1/chat/completions"}}, OperationChat},
		"embeddings":           {[]Operation{{Type: OperationRerank, Endpoint: "/v1/rerank"}, {Type: OperationEmbeddings, Endpoint: "/v1/embeddings"}}, OperationEmbeddings},
		"rerank":               {[]Operation{{Type: OperationRerank, Endpoint: "/v1/rerank"}}, OperationRerank},
		"chat then rerank":     {[]Operation{{Type: OperationChat}, {Type: OperationRerank}}, OperationRerank},
		"rerank then chat":     {[]Operation{{Type: OperationRerank}, {Type: OperationChat}}, OperationRerank},
		"also embeddings":      {[]Operation{{Type: OperationRerank}, {Type: OperationEmbeddings}, {Type: OperationChat}}, OperationRerank},
		"also completion":      {[]Operation{{Type: OperationChat}, {Type: OperationCompletions}, {Type: OperationRerank}}, OperationRerank},
		"completion":           {[]Operation{{Type: OperationRerank}, {Type: OperationCompletions}}, OperationCompletions},
		"image only":           {[]Operation{{Type: OperationImageGenerate}}, ""},
		"decision over rerank": {[]Operation{{Type: OperationRerank, Endpoint: "/v1/rerank"}, {Type: OperationDecide, Endpoint: "/v1/systemone"}}, OperationDecide},
		"chat before decision": {[]Operation{{Type: OperationDecide, Endpoint: "/v1/systemone"}, {Type: OperationChat, Endpoint: "/v1/chat/completions"}}, OperationChat},
		"no operations at all": {nil, ""},
	} {
		op, ok := Contract{Operations: tc.ops}.CheckOperation()
		if ok != (tc.want != "") || op.Type != tc.want {
			t.Errorf("%s: %+v %v", name, op, ok)
		}
	}
}
