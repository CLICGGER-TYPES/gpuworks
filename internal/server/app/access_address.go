package app

import (
	"context"
	"net/http"
	"strings"

	"gorm.io/gorm"

	"gpuworks.ai/gpuworks/internal/server/accessaddress"
	"gpuworks.ai/gpuworks/internal/server/api"
	"gpuworks.ai/gpuworks/internal/server/api/dto"
	"gpuworks.ai/gpuworks/internal/server/clustersettings"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

var _ api.AccessAddressManager = (*serverSettings)(nil)

func (a *App) configureServerSettings(
	st *store.Store,
	ha haRuntime,
	memberSettings *clustersettings.Settings,
	provSvc *provider.Service,
	readPrivateHosts func() []string,
	master string,
) {
	a.settings.replicated = st.RuntimeBackend().Replicated()
	a.settings.clusterMember = ha != nil && ha.clusterMember()
	a.settings.cluster = memberSettings
	a.settings.store = st
	a.settings.markers = st.PluginMarkers
	a.settings.dataFileTenancy = a.dataFileTenancy
	a.settings.readPrivateHosts = readPrivateHosts
	a.settings.installID = installIDOf(master)
	responder, checkerDeps := buildAccessAddressResponderAndHooks(a, st, ha)
	checkerDeps.CountHTTPSNodes = func(context.Context) int {
		return countHTTPSNodes(st, a.hub)
	}
	svc := accessaddress.NewService(accessaddress.ServiceDeps{
		Log:     a.log,
		Checker: accessaddress.NewChecker(checkerDeps),
		ReadSaved: func() (string, bool, error) {
			v, ok, err := st.ReadAccessAddress()
			return v.URL, ok, err
		},
		SaveURL: func(ctx context.Context, normalizedURL string) (int, error) {
			staying := 0
			err := st.SetAccessAddress(ctx, normalizedURL, func(tx *gorm.DB) error {
				var rerr error
				staying, rerr = store.RewriteEntryServerURLsTx(tx, normalizedURL)
				return rerr
			})
			return staying, err
		},
		ClearURL: st.ClearAccessAddress,
	})
	a.settings.entryProof = responder
	a.settings.accessAddress = svc
	if a.settings.slurm == nil {
		a.settings.slurm = slurmcluster.New()
	}
	a.settings.converger = a.wireAccessAddressConverger(a.termStore, provSvc, a.settings.slurm, svc)
}

func (s *serverSettings) SlurmMemory() *slurmcluster.Memory {
	if s == nil {
		return nil
	}
	return s.slurm
}

func (s *serverSettings) NodeAccessAddressStates() map[string]string {
	if s == nil || s.converger == nil {
		return nil
	}
	return s.converger.NodeStates()
}

func countHTTPSNodes(st *store.Store, h interface{ DialedServerURL(string) string }) int {
	if st == nil {
		return 0
	}
	rows, err := st.ListNodeServerURLs()
	if err != nil {
		return 0
	}
	count := 0
	for _, n := range rows {
		if n.ConnectMode == "server_dial" {
			continue
		}
		u := n.ServerURL
		if h != nil {
			if live := h.DialedServerURL(n.UUID); live != "" {
				u = live
			}
		}
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(u)), "https://") {
			count++
		}
	}
	return count
}

func (s *serverSettings) ServeEntryProof(w http.ResponseWriter, r *http.Request) {
	if s.entryProof == nil {
		http.Error(w, "entry proof unavailable", http.StatusServiceUnavailable)
		return
	}
	s.entryProof.ServeHTTP(w, r)
}

func (s *serverSettings) AccessAddressStatus(ctx context.Context) (dto.AccessAddressStatus, error) {
	if s.accessAddress == nil {
		return dto.AccessAddressStatus{
			Convergence: dto.AccessAddressConvergence{Buckets: []dto.AccessAddressConvergenceBucket{}},
			Entries:     []dto.AccessAddressEntry{},
		}, nil
	}
	st, err := s.accessAddress.Status(ctx)
	if err != nil {
		return dto.AccessAddressStatus{}, err
	}
	return toDTOAccessAddressStatus(st), nil
}

func (s *serverSettings) CheckAccessAddress(ctx context.Context, rawURL string) dto.AccessAddressCheck {
	if s.accessAddress == nil {
		return dto.AccessAddressCheck{URL: rawURL, Items: []dto.AccessAddressCheckItem{}}
	}
	return toDTOCheckResult(s.accessAddress.Check(ctx, rawURL))
}

func (s *serverSettings) SaveAccessAddress(ctx context.Context, rawURL, actor string) (dto.AccessAddressSaveResponse, bool, error) {
	if s.accessAddress == nil {
		return dto.AccessAddressSaveResponse{}, false, nil
	}
	out, ok, err := s.accessAddress.Save(ctx, rawURL, actor)
	if err != nil {
		return dto.AccessAddressSaveResponse{}, false, err
	}
	return toDTOSaveOutcome(out), ok, nil
}

func (s *serverSettings) ClearAccessAddress(ctx context.Context, actor string) error {
	if s.accessAddress == nil {
		return nil
	}
	return s.accessAddress.Clear(ctx, actor)
}

func (s *serverSettings) RetryAccessAddressReverted(ctx context.Context, req dto.AccessAddressRetryRequest, actor string) (dto.AccessAddressRetryResponse, error) {
	if s.accessAddress == nil {
		return dto.AccessAddressRetryResponse{Items: []dto.AccessAddressRetryItem{}}, nil
	}
	items, err := s.accessAddress.RetryReverted(ctx, req.NodeUUIDs, req.Filter == "reverted", req.ExpectedTotal, actor)
	if err != nil {
		return dto.AccessAddressRetryResponse{}, err
	}
	resp := dto.AccessAddressRetryResponse{
		Items: make([]dto.AccessAddressRetryItem, 0, len(items)),
		Total: len(items),
	}
	for _, it := range items {
		if it.OK {
			resp.Succeeded++
		} else {
			resp.Failed++
		}
		resp.Items = append(resp.Items, dto.AccessAddressRetryItem{
			NodeUUID: it.NodeUUID,
			OK:       it.OK,
			Code:     it.Code,
			Params:   toDTOCheckParams(it.Params),
			Message:  it.Message,
		})
	}
	return resp, nil
}

func toDTOCheckParams(raw map[string]any) *dto.AccessAddressCheckParams {
	if len(raw) == 0 {
		return nil
	}
	p := &dto.AccessAddressCheckParams{}
	if v, ok := raw["field"].(string); ok {
		p.Field = v
	}
	if v, ok := raw["reason"].(string); ok {
		p.Reason = v
	}
	if v, ok := raw["host"].(string); ok {
		p.Host = v
	}
	if v, ok := raw["member"].(string); ok {
		p.Member = v
	}
	if v, ok := raw["members"].([]string); ok {
		p.Members = append([]string(nil), v...)
	}
	if v, ok := raw["status"].(int); ok {
		p.Status = v
	}
	if v, ok := raw["refusal"].(string); ok {
		p.Refusal = v
	}
	if v, ok := raw["count"].(int); ok {
		p.Count = v
	}
	return p
}

func toDTOCheckResult(r accessaddress.CheckResult) dto.AccessAddressCheck {
	items := make([]dto.AccessAddressCheckItem, 0, len(r.Items))
	for _, it := range r.Items {
		items = append(items, dto.AccessAddressCheckItem{
			ID:      it.ID,
			Status:  it.Status,
			Code:    it.Code,
			Params:  toDTOCheckParams(it.Params),
			Message: it.Message,
		})
	}
	return dto.AccessAddressCheck{
		OK:        r.OK,
		URL:       r.URL,
		CheckedAt: r.CheckedAt,
		Holder:    r.Holder,
		Items:     items,
	}
}

func toDTOEntries(entries []accessaddress.EntryStatus) []dto.AccessAddressEntry {
	out := make([]dto.AccessAddressEntry, 0, len(entries))
	for _, e := range entries {
		out = append(out, dto.AccessAddressEntry{
			Kind:        e.Kind,
			UUID:        e.UUID,
			Name:        e.Name,
			ServerURL:   e.ServerURL,
			Managed:     e.Managed,
			NeedsApply:  e.NeedsApply,
			Status:      e.Status,
			Code:        e.Code,
			FailedNodes: e.FailedNodes,
			Command:     e.Command,
		})
	}
	return out
}

func toDTOAccessAddressStatus(st accessaddress.Status) dto.AccessAddressStatus {
	var chk *dto.AccessAddressCheck
	if st.Check != nil {
		c := toDTOCheckResult(*st.Check)
		chk = &c
	}
	buckets := make([]dto.AccessAddressConvergenceBucket, 0, len(st.Convergence.Buckets))
	for _, b := range st.Convergence.Buckets {
		samples := make([]dto.AccessAddressNodeSample, 0, len(b.Samples))
		for _, sm := range b.Samples {
			samples = append(samples, dto.AccessAddressNodeSample{
				NodeUUID: sm.NodeUUID,
				NodeName: sm.NodeName,
				Code:     sm.Code,
				Reason:   sm.Reason,
				Reverts:  sm.Reverts,
			})
		}
		buckets = append(buckets, dto.AccessAddressConvergenceBucket{
			State:   b.State,
			Count:   b.Count,
			Samples: samples,
		})
	}
	return dto.AccessAddressStatus{
		URL:               st.URL,
		Check:             chk,
		Holder:            st.Holder,
		PinCount:          st.PinCount,
		PinsLastChangedAt: st.PinsLastChangedAt,
		Convergence: dto.AccessAddressConvergence{
			Known:   st.Convergence.Known,
			Total:   st.Convergence.Total,
			Buckets: buckets,
		},
		Entries: toDTOEntries(st.Entries),
	}
}

func toDTOSaveOutcome(out accessaddress.SaveOutcome) dto.AccessAddressSaveResponse {
	return dto.AccessAddressSaveResponse{
		URL:                 out.URL,
		Check:               toDTOCheckResult(out.Check),
		Holder:              out.Holder,
		PinCount:            out.PinCount,
		PinsLastChangedAt:   out.PinsLastChangedAt,
		HTTPSNodesStaying:   out.HTTPSNodesStaying,
		HTTPSEntriesStaying: out.HTTPSEntriesStaying,
		ManualKubeEntries:   toDTOEntries(out.ManualKubeEntries),
		ManualSlurmEntries:  toDTOEntries(out.ManualSlurmEntries),
	}
}
