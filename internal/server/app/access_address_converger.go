package app

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/accessaddress"
	"gpuworks.ai/gpuworks/internal/server/hub"
	"gpuworks.ai/gpuworks/internal/server/kubemanifest"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/slurmboot"
	"gpuworks.ai/gpuworks/internal/server/slurmcluster"
	"gpuworks.ai/gpuworks/internal/server/store"
)

func (a *App) wireAccessAddressConverger(
	termStore *store.Store,
	provSvc *provider.Service,
	slurmMem *slurmcluster.Memory,
	svc *accessaddress.Service,
) *accessaddress.Converger {
	conv := accessaddress.NewConverger(accessaddress.ConvergerDeps{
		Log: a.log,
		ReadSaved: func() (string, bool, error) {
			v, ok, err := termStore.ReadAccessAddress()
			return v.URL, ok, err
		},
		RunCheck: func(ctx context.Context, rawURL string) (accessaddress.CheckResult, []string) {
			res := svc.Check(ctx, rawURL)
			return res, svc.Pins()
		},
		ActivePins: svc.Pins,
		NodeSnapshots: func() ([]accessaddress.NodeSnapshot, error) {
			rows, err := termStore.ListNodeServerURLs()
			if err != nil {
				return nil, err
			}
			out := make([]accessaddress.NodeSnapshot, 0, len(rows))
			for _, r := range rows {
				out = append(out, accessaddress.NodeSnapshot{
					ID:             r.ID,
					UUID:           r.UUID,
					Name:           r.Name,
					ServerURL:      r.ServerURL,
					ConnectMode:    r.ConnectMode,
					Online:         r.State == store.NodeStateOnline,
					KubeClusterID:  r.KubeClusterID,
					SlurmClusterID: r.SlurmClusterID,
				})
			}
			return out, nil
		},
		ListEntries: func() ([]accessaddress.EntrySnapshot, error) {
			return listAccessAddressEntries(termStore)
		},
		DialedServerURL: a.hub.DialedServerURL,
		SessionOnline:   a.hub.Online,
		SessionCaps:     a.hub.SessionCaps,
		Push:            a.hub.PushAccessAddress,
		ReapplyEntry: func(ctx context.Context, entry accessaddress.EntrySnapshot) error {
			return reapplyAccessAddressEntry(ctx, termStore, provSvc, slurmMem, entry)
		},
	})

	svc.AttachConverger(conv)
	a.hub.SetAccessAddressHooks(&hub.AccessAddressHooks{
		ActiveURL:    conv.ActiveURL,
		DesiredFor:   conv.DesiredFor,
		OnHello:      conv.OnHello,
		OnStatus:     conv.OnStatus,
		OnDisconnect: conv.OnDisconnect,
		VerifyProof: func(req proto.AccessAddressVerifyRequest) proto.AccessAddressVerifyResult {
			return svc.VerifyAgentProof(context.Background(), req)
		},
	})
	return conv
}

func (s *serverSettings) runAccessAddressConvergerBeside(ctx context.Context, other func(context.Context)) {
	if s == nil || s.converger == nil {
		other(ctx)
		return
	}
	s.converger.RunBeside(ctx, other)
}

func (s *serverSettings) forgetAccessAddressNodes(ids []uint) {
	if s == nil || s.converger == nil {
		return
	}
	s.converger.ForgetNodes(ids)
}

func listAccessAddressEntries(st *store.Store) ([]accessaddress.EntrySnapshot, error) {
	var out []accessaddress.EntrySnapshot
	kubes, err := st.KubeClusters()
	if err != nil {
		return nil, err
	}
	for _, c := range kubes {
		cmd := ""
		if c.ProviderID == nil && c.RevokedAt == nil && strings.TrimSpace(c.Token) != "" {
			manifestURL := strings.TrimRight(c.ServerURL, "/") + "/kube/manifest.yaml?token=" + url.QueryEscape(c.Token)
			cmd = "kubectl delete priorityclass " + kubemanifest.PriorityClass(c.Namespace) + " --ignore-not-found && kubectl apply -f '" + manifestURL + "'"
		}
		out = append(out, accessaddress.EntrySnapshot{
			Kind:         "kubernetes",
			ID:           c.ID,
			UUID:         c.UUID,
			Name:         c.Name,
			ServerURL:    c.ServerURL,
			Managed:      c.ProviderID != nil,
			Revoked:      c.RevokedAt != nil,
			ApplyCommand: cmd,
		})
	}
	slurms, err := st.SlurmClusters()
	if err != nil {
		return nil, err
	}
	for _, c := range slurms {
		cmd := ""
		if c.ProviderID == nil && c.RevokedAt == nil && strings.TrimSpace(c.Token) != "" {
			cmd = slurmboot.SetupCommand(c.ServerURL, c.Token)
		}
		out = append(out, accessaddress.EntrySnapshot{
			Kind:         "slurm",
			ID:           c.ID,
			UUID:         c.UUID,
			Name:         c.Name,
			ServerURL:    c.ServerURL,
			Managed:      c.ProviderID != nil,
			Revoked:      c.RevokedAt != nil,
			ApplyCommand: cmd,
		})
	}
	return out, nil
}

func reapplyAccessAddressEntry(ctx context.Context, st *store.Store, provSvc *provider.Service, slurmMem *slurmcluster.Memory, entry accessaddress.EntrySnapshot) error {
	if provSvc == nil {
		return errors.New("provider service unavailable")
	}
	switch entry.Kind {
	case "kubernetes":
		c, err := st.KubeClusterByUUID(entry.UUID)
		if err != nil {
			return err
		}
		if c.ProviderID == nil || c.RevokedAt != nil {
			return nil
		}
		poolsByID, err := st.KubeClusterPools(c.ID)
		if err != nil {
			return err
		}
		manifest, err := renderManagedKubeManifest(*c, poolsByID[c.ID])
		if err != nil {
			return err
		}
		_, err = provSvc.ApplyToCluster(ctx, *c.ProviderID, c.ProviderClusterID, manifest, false)
		return err
	case "slurm":
		c, err := st.SlurmClusterByUUID(entry.UUID)
		if err != nil {
			return err
		}
		if c.ProviderID == nil || c.RevokedAt != nil {
			return nil
		}
		target, err := provSvc.SlurmApplyTarget(ctx, *c.ProviderID, c.ProviderClusterID, 5*time.Minute)
		if err != nil {
			return err
		}
		if slurmMem == nil {
			return errors.New("slurm setup code store unavailable")
		}
		code, err := slurmMem.IssueSetupCode(c.ID)
		if err != nil {
			return err
		}
		defer slurmMem.DiscardSetupCode(code)
		setupURL := strings.TrimRight(c.ServerURL, "/") + "/slurm/setup.sh?once=" + code
		res, err := provSvc.RunSlurmSetup(ctx, target, provider.SlurmApplyRequest{
			Mode:      provider.SlurmModeSetup,
			SetupURL:  setupURL,
			ExpectGPU: target.ExpectGPU,
			ServerURL: c.ServerURL,
		})
		if err != nil {
			return err
		}
		slurmMem.Reached(c.ID, res.Reach)
		slurmMem.SetupRan(c.ID)
		return nil
	default:
		return nil
	}
}

func renderManagedKubeManifest(c store.KubeCluster, pools []store.KubeClusterPool) (string, error) {
	sel, err := kubemanifest.ParseNodeSelector(c.NodeSelector)
	if err != nil {
		return "", err
	}
	var poolLabel string
	poolIDs := make([]string, 0, len(pools))
	for _, p := range pools {
		if poolLabel == "" {
			poolLabel = p.LabelKey
		}
		poolIDs = append(poolIDs, p.PoolID)
	}
	img := strings.TrimSpace(c.AgentImage)
	if img == "" {
		img = kubemanifest.AgentImage(c.AgentImageSource)
	}
	return kubemanifest.Render(kubemanifest.Params{
		PoolLabel:        poolLabel,
		PoolIDs:          poolIDs,
		ClusterName:      c.Name,
		Namespace:        c.Namespace,
		ServerURL:        c.ServerURL,
		Token:            c.Token,
		AgentImage:       img,
		NodeSelector:     sel,
		ImagePullSecret:  c.ImagePullSecret,
		ContainerdSocket: c.ContainerdSocket,
		StateDir:         c.StateDir,
		APIServer:        c.APIServer,
		MountRoot:        store.DefaultStorageDirs().MountRoot,
		Priority:         c.Priority,
		AllowPreemption:  c.AllowPreemption,
	})
}
