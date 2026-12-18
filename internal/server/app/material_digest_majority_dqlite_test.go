//go:build linux && dqlite

package app

import (
	"net/http"
	"strings"
	"sync"
	"testing"
)

// ADR 0115's majority hold is unchanged by the digest cache (ADR 0109
// decision 10, amendment of 2026-12-12): a member that answers the probe of
// a copy it holds a receipt for with 429 (too many reads, no verdict) is
// sent the file again and counts toward the majority, as before. A Put
// during a back-fill therefore does not fail where it succeeded.
//
//	GPUWORKS_DQLITE_BIN=<helper> go test -tags=dqlite,nosqlite3 ./internal/server/app -count=1 -run '^TestNativeABusyHolderIsSentTheCopyAgainAndCounts$'
func TestNativeABusyHolderIsSentTheCopyAgainAndCounts(t *testing.T) {
	b := newBatchFileFixture(t)
	ctx := b.ctx
	content := []byte(`{"custom_id":"a","method":"POST","url":"/v1/chat/completions","body":{}}` + "\n")
	path, digest := b.write(t, 0, "file-000000000000000000000003", content)
	size := int64(len(content))
	// Member 2 is down from the start, so the first hold's majority is
	// member 1's receipt and nothing else.
	b.set(&b.down, 2, true)
	if err := holdMaterialOnMajority(ctx, b.bundles[0].dataDir, b.stores[0], b.bundles[0], digest, path, size, enrollmentNativeLog()); err != nil {
		t.Fatalf("first hold: %v", err)
	}
	if ok, err := b.stores[0].HasMaterialRemoteReceipt(ctx, digest, b.member(1), size); err != nil || !ok {
		t.Fatalf("receipt for member 1 = %v, %v", ok, err)
	}

	// Member 2 still stopped, member 1 busy on every probe: only a resend
	// to member 1 makes the majority.
	var mu sync.Mutex
	probes, sends := 0, 0
	b.candidateGrantFixture.mu.Lock()
	down := b.candidateGrantFixture.intercept
	b.candidateGrantFixture.intercept = func(index int, w http.ResponseWriter, r *http.Request) bool {
		if index == 1 && strings.HasPrefix(r.URL.Path, materialReplicaPath+"/") {
			mu.Lock()
			defer mu.Unlock()
			if r.Method == http.MethodHead {
				probes++
				errMaterialReadBusy.write(w)
				return true
			}
			sends++
		}
		return down(index, w, r)
	}
	b.candidateGrantFixture.mu.Unlock()
	if err := holdMaterialOnMajority(ctx, b.bundles[0].dataDir, b.stores[0], b.bundles[0], digest, path, size, enrollmentNativeLog()); err != nil {
		t.Fatalf("hold with member 1 busy on its probe: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if probes == 0 || sends == 0 {
		t.Fatalf("probes %d, sends %d: want the busy probe followed by a resend", probes, sends)
	}
}
