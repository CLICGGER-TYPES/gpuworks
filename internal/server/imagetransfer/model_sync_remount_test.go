package imagetransfer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/messages"
)

func TestAModelCopyRefusedForARemountSaysWhichSide(t *testing.T) {
	remounting := messages.NewProductError(proto.ErrorStorageRemounting, "the storage mounted on /mnt/a is being remounted; try again", nil)
	for _, c := range []struct {
		name       string
		refuses    string
		refusal    error
		wantTarget bool
		remount    bool
	}{
		{"target listen", proto.RPCModelSyncListen, remounting, true, true},
		{"source send", proto.RPCModelSyncSend, remounting, false, true},
		{"target refuses otherwise", proto.RPCModelSyncListen, messages.NewProductError(proto.ErrorPeerTargetDiskFull, "insufficient disk space", nil), false, false},
		{"source fails otherwise", proto.RPCModelSyncSend, errors.New("source disconnected"), false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			call := func(_ context.Context, _ string, method string, _ any, _ bool) (json.RawMessage, error) {
				if method == c.refuses {
					return nil, c.refusal
				}
				switch method {
				case proto.RPCModelSyncListen:
					return mustJSON(t, proto.ModelSyncListenResult{Endpoints: []string{"10.0.0.2:39123"}, Fingerprint: strings.Repeat("a", 64), TransferID: "t"}), nil
				case proto.RPCModelSyncStop:
					return mustJSON(t, map[string]string{"status": "stopping"}), nil
				}
				return nil, errors.New("unexpected method " + method)
			}
			_, err := coordinateModelCopy(context.Background(), proto.ModelSyncCopyRequest{
				TransferID: "t", Key: "7-9", SourceNodeUUID: "source", SourcePath: "src", TargetNodeUUID: "target", TargetPath: "dst",
			}, strings.Repeat("c", 64), call)
			var refusal *messages.PeerRemountRefusal
			if got := errors.As(err, &refusal); got != c.remount {
				t.Fatalf("remount refusal = %v (err %v), want %v", got, err, c.remount)
			}
			if c.remount && refusal.Target != c.wantTarget {
				t.Fatalf("refusal.Target = %v, want %v", refusal.Target, c.wantTarget)
			}
			if !c.remount && err == nil {
				t.Fatal("refused copy returned no error")
			}
		})
	}
}
