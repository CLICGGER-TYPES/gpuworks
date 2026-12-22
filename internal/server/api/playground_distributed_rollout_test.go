package api

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/network"
	"gpuworks.ai/gpuworks/internal/server/proxy"
	"gpuworks.ai/gpuworks/internal/server/proxy/storeplane"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type playgroundRolloutHub struct {
	follower        string
	followerOffline atomic.Bool
}

func (*playgroundRolloutHub) OpenTunnel(context.Context, string, string) (net.Conn, error) {
	return nil, errors.New("the catalog must not open a tunnel")
}

func (h *playgroundRolloutHub) Online(node string) bool {
	return node != h.follower || !h.followerOffline.Load()
}

func (*playgroundRolloutHub) Reconnecting(string) bool { return false }

func TestPlaygroundCatalogInputsRequireReadyDistributedRollouts(t *testing.T) {
	for _, layout := range []string{"generation", "legacy"} {
		t.Run(layout, func(t *testing.T) {
			h, st, _, _, _ := tenantFixture(t)
			leader, err := st.RegisterNode("leader", store.HashToken("leader-token"), "leader")
			if err != nil {
				t.Fatal(err)
			}
			follower, err := st.RegisterNode("follower", store.HashToken("follower-token"), "follower")
			if err != nil {
				t.Fatal(err)
			}
			hub := &playgroundRolloutHub{follower: follower.UUID}
			gateway := proxy.New(storeplane.New(st), network.New(st, network.StoreCatalog{Store: st}), hub, nil, 0)
			t.Cleanup(gateway.Close)
			h.d.Gateway.PlaygroundFilter = storeplane.PlaygroundFilter(gateway.PlaygroundFilter)

			model, err := st.UpsertModel(&store.Model{
				Source: "huggingface", SourceID: "test/distributed-translation", Revision: "main", Name: "translation",
				Operations: `[{"type":"openai.chat"}]`, InputModalities: `["text","image"]`,
			})
			if err != nil {
				t.Fatal(err)
			}
			add := func(name string, nodes int, group string, attempt int, args []string) uint {
				t.Helper()
				// Rows created before served-name uniqueness may share a name.
				dep := &store.Deployment{TenantID: store.DefaultTenantID, ModelID: model.ID, NodeID: leader.ID,
					ServedName: "translation", NNodes: nodes, Engine: "vllm", State: store.DeployActive}
				if err := st.DB().Create(dep).Error; err != nil {
					t.Fatal(err)
				}
				state, err := json.Marshal(proto.InstanceDesiredState{ResolvedLaunch: proto.ResolvedLaunch{Argv: args}})
				if err != nil {
					t.Fatal(err)
				}
				in := &store.Instance{DeploymentID: dep.ID, NodeID: leader.ID, UUID: name, APIPort: 30000,
					State: proto.InstRunning, DesiredStateJSON: string(state), DistGroup: group, DistAttempt: attempt}
				if group != "" {
					in.NNodes = nodes
				}
				if _, err := st.CreateInstance(in); err != nil {
					t.Fatal(err)
				}
				return dep.ID
			}
			group, attempt := "translation-old", 2
			if layout == "legacy" {
				group, attempt = "", 0
			}
			old := add("text-only", 2, group, attempt, []string{"--limit-mm-per-prompt.image", "0"})
			current := add("vision", 1, "", 0, nil)
			check := func(want ...string) {
				t.Helper()
				rec := httptest.NewRecorder()
				h.playgroundModels(rec, httptest.NewRequest(http.MethodGet, "/api/v1/playground/models", nil))
				var catalog dto.PlaygroundCatalog
				if err := json.Unmarshal(rec.Body.Bytes(), &catalog); err != nil || rec.Code != http.StatusOK || len(catalog.Models) != 1 {
					t.Fatalf("HTTP %d %s", rec.Code, rec.Body)
				}
				if model := catalog.Models[0]; model.DeploymentID != current || !slices.Equal(model.InputModalities, want) {
					t.Errorf("deployment %d inputs %v, want %d %v", model.DeploymentID, model.InputModalities, current, want)
				}
			}
			addFollower := func(name string, generation int) {
				t.Helper()
				_, err := st.CreateInstance(&store.Instance{DeploymentID: old, NodeID: follower.ID, UUID: name,
					Headless: true, NodeRank: 1, State: proto.InstRunning, DistGroup: group, DistAttempt: generation})
				if err != nil {
					t.Fatal(err)
				}
			}
			check("text", "image")
			if layout == "generation" {
				addFollower("previous-follower", attempt-1)
				check("text", "image")
			}
			addFollower("current-follower", attempt)
			check("text")
			hub.followerOffline.Store(true)
			check("text", "image")
		})
	}
}
