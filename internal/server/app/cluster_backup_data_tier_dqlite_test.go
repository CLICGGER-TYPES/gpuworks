//go:build linux && dqlite

package app

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/server/benchexec"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/cluster"
	"gpuworks.ai/gpuworks/internal/server/cluster/identity"
	"gpuworks.ai/gpuworks/internal/server/cluster/storagetier"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/packages"
	"gpuworks.ai/gpuworks/internal/server/inferencecatalog/seed"
	"gpuworks.ai/gpuworks/internal/server/materialsync"
	"gpuworks.ai/gpuworks/internal/server/messages"
	"gpuworks.ai/gpuworks/internal/server/store"
)

type backupDataTierClusterFixture struct {
	clusterID string
	pin       string
	trust     *identity.Trust
	authority *identity.Authority
	ca        []byte
	caKey     []byte
	keys      []string
	dataDirs  []string
	databases []*cluster.Database
	dbClosed  []bool
	stores    []*store.Store
	bundles   []*enrollmentBundle
	receivers []*materialReceiver
	servers   []*httptest.Server
	srvClosed []bool

	mu        sync.Mutex
	intercept func(member int, w http.ResponseWriter, r *http.Request) bool
}

func (f *backupDataTierClusterFixture) closeMember(t *testing.T, idx int) {
	t.Helper()
	if !f.srvClosed[idx] {
		f.srvClosed[idx] = true
		f.servers[idx].Close()
	}
	if !f.dbClosed[idx] {
		f.dbClosed[idx] = true
		if err := f.databases[idx].Close(); err != nil {
			t.Errorf("close member %d database: %v", idx, err)
		}
	}
}

func (f *backupDataTierClusterFixture) setIntercept(fn func(member int, w http.ResponseWriter, r *http.Request) bool) {
	f.mu.Lock()
	f.intercept = fn
	f.mu.Unlock()
}

func newBackupDataTierClusterFixture(t *testing.T, ctx context.Context) *backupDataTierClusterFixture {
	t.Helper()
	hosts := []string{"127.0.0.1", "127.0.0.2", "127.0.0.3"}
	databaseListeners, databasePort := reserveBootstrapAliasPorts(t, hosts)
	enrollmentListeners, _ := reserveBootstrapAliasPorts(t, hosts)

	now := time.Now().UTC()
	clusterID := strings.Repeat("b", 32)
	ca, caKey, err := identity.NewAuthority(clusterID, now)
	if err != nil {
		t.Fatal(err)
	}
	pin, err := identity.CertificateFingerprint(ca)
	if err != nil {
		t.Fatal(err)
	}
	trust, err := identity.NewTrust(ca, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	authority, err := identity.LoadAuthority(ca, caKey, clusterID, pin, now)
	if err != nil {
		t.Fatal(err)
	}
	expected := store.ClusterIdentity{ClusterID: clusterID, CAFingerprint: pin, Protocol: store.ClusterProtocolVersion}

	f := &backupDataTierClusterFixture{
		clusterID: clusterID,
		pin:       pin,
		trust:     trust,
		authority: authority,
		ca:        ca,
		caKey:     caKey,
		dbClosed:  make([]bool, len(hosts)),
		srvClosed: make([]bool, len(hosts)),
	}

	var configs []cluster.DatabaseConfig
	var certificates, privateKeys [][]byte
	policy := identity.TransportPolicy{ClusterID: clusterID, CAFingerprint: pin, Revision: 1}
	for i := range hosts {
		address := net.JoinHostPort(hosts[i], strconv.Itoa(databasePort))
		key, err := identity.NewMemberKey()
		if err != nil {
			t.Fatal(err)
		}
		csr, err := identity.NewMemberCSR(key)
		if err != nil {
			t.Fatal(err)
		}
		fingerprint, err := identity.CSRKeyFingerprint(csr)
		if err != nil {
			t.Fatal(err)
		}
		certificate, err := authority.IssueMember(csr, fingerprint, address, now, time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		dataDir := t.TempDir()
		if err := os.Chmod(dataDir, 0o700); err != nil {
			t.Fatal(err)
		}
		f.dataDirs = append(f.dataDirs, dataDir)
		configs = append(configs, cluster.DatabaseConfig{
			Dir:     filepath.Join(dataDir, "gpuworks.db.dqlite"),
			Address: address,
			Name:    "gpuworks.db",
		})
		certificates = append(certificates, certificate)
		privateKeys = append(privateKeys, key)
		f.keys = append(f.keys, fingerprint)
		policy.AllowedKeys = append(policy.AllowedKeys, fingerprint)
	}
	slices.Sort(policy.AllowedKeys)

	for i, cfg := range configs {
		transportDir := filepath.Join(cfg.Dir, ".transport")
		if err := os.MkdirAll(transportDir, 0o700); err != nil {
			t.Fatal(err)
		}
		policyPath := filepath.Join(transportDir, "policy.json")
		if err := identity.PublishTransportPolicy(policyPath, 0, policy); err != nil {
			t.Fatal(err)
		}
		if i > 0 {
			cfg.Seeds = []string{configs[0].Address}
		}
		if err := databaseListeners[i].Close(); err != nil {
			t.Fatal(err)
		}
		db, err := cluster.OpenAuthorizedDatabase(ctx, cfg, policyPath, trust, certificates[i], privateKeys[i])
		if err != nil {
			t.Fatal(err)
		}
		f.databases = append(f.databases, db)
		idx := i
		t.Cleanup(func() {
			if !f.dbClosed[idx] {
				f.dbClosed[idx] = true
				if err := db.Close(); err != nil {
					t.Error(err)
				}
			}
		})
		if i == 0 {
			st, err := store.OpenReplicated(ctx, db.SQL, db.Scheduling, bus.New(), store.ReplicatedBackend())
			if err != nil {
				t.Fatal(err)
			}
			if err := st.InitializeSchema(ctx); err != nil {
				t.Fatal(err)
			}
			if _, err := st.InitializeClusterIdentity(ctx, expected); err != nil {
				t.Fatal(err)
			}
			if _, err := st.InitializeClusterSeedAdmission(ctx, clusterID, f.keys[0], configs[0].Address); err != nil {
				t.Fatal(err)
			}
			admin := store.User{TenantID: store.DefaultTenantID, Username: "backup-tier-admin", Role: "admin"}
			if err := st.DB().Create(&admin).Error; err != nil {
				t.Fatal(err)
			}
			for index := 1; index < len(hosts); index++ {
				_, token, err := st.IssueClusterInvitation(ctx, clusterID, admin.ID, time.Minute)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := st.ClaimClusterInvitation(ctx, clusterID, token, f.keys[index], configs[index].Address); err != nil {
					t.Fatal(err)
				}
			}
		}
	}

	for {
		members, err := f.databases[0].Members(ctx)
		voters := 0
		for _, m := range members {
			if m.Role == "voter" {
				voters++
			}
		}
		if err == nil && len(members) == 3 && voters == 3 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(20 * time.Millisecond):
		}
	}

	master := []byte("shared cluster backup master key")
	for i, db := range f.databases {
		st, err := store.OpenJoinedMemberStore(ctx, db, bus.New())
		if err != nil {
			t.Fatal(err)
		}
		f.stores = append(f.stores, st)

		pair, err := tls.X509KeyPair(append(bytes.Clone(certificates[i]), ca...), privateKeys[i])
		if err != nil {
			t.Fatal(err)
		}
		serverTLS, err := enrollmentClientTLS(&tls.Config{MinVersion: tls.VersionTLS13, Certificates: []tls.Certificate{pair}}, ca)
		if err != nil {
			t.Fatal(err)
		}
		memberCert, err := identity.NewMemberCertificate(trust, certificates[i], privateKeys[i], now, identity.MemberCertificateOptions{Chain: true})
		if err != nil {
			t.Fatal(err)
		}
		bundle := &enrollmentBundle{
			info: EnrollmentInfo{
				ClusterID:     clusterID,
				CAFingerprint: pin,
				Protocol:      store.ClusterProtocolVersion,
				StorageTier:   storagetier.Standard.Recorded(),
			},
			tls:     serverTLS,
			trust:   trust,
			ca:      ca,
			caKey:   caKey,
			issuer:  authority,
			member:  memberCert,
			dataDir: f.dataDirs[i],
		}
		f.bundles = append(f.bundles, bundle)

		receiverRoot := filepath.Join(f.dataDirs[i], "material-replicas")
		if err := os.MkdirAll(receiverRoot, 0o700); err != nil {
			t.Fatal(err)
		}
		receiver, err := newMaterialReceiver(receiverRoot, db.ID)
		if err != nil {
			t.Fatal(err)
		}
		f.receivers = append(f.receivers, receiver)

		handler := enrollmentMaterialHandlerWithReceiver(bundle, st, http.NotFoundHandler(), nil, receiver)
		idx := i
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			f.mu.Lock()
			intercept := f.intercept
			f.mu.Unlock()
			if intercept != nil && intercept(idx, w, r) {
				return
			}
			handler.ServeHTTP(w, r)
		}))
		if err := server.Listener.Close(); err != nil {
			t.Fatal(err)
		}
		server.Listener = enrollmentListeners[i]
		server.TLS = serverTLS.Clone()
		server.StartTLS()
		f.servers = append(f.servers, server)
		t.Cleanup(func() {
			if !f.srvClosed[idx] {
				f.srvClosed[idx] = true
				server.Close()
			}
		})

		bundle.info.PublicURL = server.URL
		bundle.info.ListenAddress = server.Listener.Addr().String()
		if err := st.SetClusterEnrollmentOriginForVerifiedKey(ctx, expected, f.keys[i], server.URL); err != nil {
			t.Fatal(err)
		}

		if err := os.WriteFile(filepath.Join(f.dataDirs[i], "master.key"), master, 0o600); err != nil {
			t.Fatal(err)
		}
		rawInfo, err := json.Marshal(bundle.info)
		if err != nil {
			t.Fatal(err)
		}
		enrollDir := filepath.Join(f.dataDirs[i], enrollmentDirectory)
		if err := os.Mkdir(enrollDir, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, body := range map[string][]byte{
			"config.json":    rawInfo,
			"ca.pem":         ca,
			"ca.key":         caKey,
			"server.pem":     certificates[i],
			"server.key":     privateKeys[i],
			"master.binding": enrollmentMasterBinding(caKey, master),
		} {
			if err := os.WriteFile(filepath.Join(enrollDir, name), body, 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := readEnrollmentBundle(f.dataDirs[i], false); err != nil {
			t.Fatal(err)
		}
	}

	var transportMembers []store.ClusterTransportMember
	for i := range hosts {
		transportMembers = append(transportMembers, store.ClusterTransportMember{
			ID:               f.databases[i].ID,
			Address:          configs[i].Address,
			Role:             "voter",
			KeyFingerprint:   f.keys[i],
			EnrollmentOrigin: f.bundles[i].info.PublicURL,
		})
	}
	for _, rec := range f.receivers {
		rec.holders.observeMembers(transportMembers)
		rec.holders.open()
	}
	return f
}

// GWKS-1195, ADR 0148: a data-tier file (benchmark tokenizer) present only on
// member 0 is fetched within deadline when member 1 runs BackupCluster while
// member 0 is online; when member 0 stalls past the fetch deadline or is
// stopped, BackupCluster on member 1 still succeeds, omits the missing
// tokenizer from the archive, and lists it in Manifest.MissingMaterials with
// MATERIAL_NOT_ON_THIS_MEMBER. Restoring from that archive succeeds without
// refusing, and background completion fetches the tokenizer once a holder
// answers again.
func TestClusterBackupDataTierPeerFetchOmissionAndRestoreBackfill(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 240*time.Second)
	defer cancel()
	f := newBackupDataTierClusterFixture(t, ctx)

	tokenizerBody := []byte(`{"version":"1.0","model":{"type":"BPE","vocab":{"hello":0},"merges":[]}}`)
	tokenizerDigest := tokenizerDigestOf(tokenizerBody)
	files0 := benchexec.TokenizerFiles{
		Dir: filepath.Join(f.dataDirs[0], "benchmark-artifacts"),
		Keep: func(ctx context.Context, digest, path string, size int64) error {
			raw, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			f.receivers[0].holders.recordHeld(digest, time.Now())
			_, err = persistLocalMaterialBytes(ctx, f.dataDirs[0], f.stores[0], f.databases[0].ID, digest, raw)
			return err
		},
	}
	tokName, err := files0.Store(ctx, tokenizerBody, ".json")
	if err != nil {
		t.Fatalf("store tokenizer on member 0: %v", err)
	}
	run := store.BenchmarkRun{
		TenantID:     store.DefaultTenantID,
		Name:         "data-tier-backup-tokenizer",
		LoadOrigin:   "server",
		TokenizerRef: "artifact://" + tokName,
		State:        "pending",
	}
	if _, err := f.stores[0].InTenant(store.DefaultTenantID).CreateBenchmarkRun(&run, store.BenchmarkConflictStart); err != nil {
		t.Fatal(err)
	}

	tokArchivePath := "data/benchmark-artifacts/" + tokName
	replicaArchivePath := "data/material-replicas/" + tokenizerDigest[:2] + "/" + tokenizerDigest
	member1TokPath := filepath.Join(f.dataDirs[1], "benchmark-artifacts", tokName)
	if _, err := os.Lstat(member1TokPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("member 1 should not have tokenizer locally before backup: %v", err)
	}

	// 1. Member 0 is online: BackupCluster on member 1 fetches the tokenizer
	// within deadline and includes it in the archive with no missing items.
	onlineBackup, err := BackupCluster(ctx, Config{DataDir: f.dataDirs[1]}, ClusterBackupOptions{
		Dir:     t.TempDir(),
		Timeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("backup on member 1 while holder member 0 is online: %v", err)
	}
	if len(onlineBackup.Manifest.MissingMaterials) != 0 {
		t.Fatalf("online backup missing_materials = %+v, want empty", onlineBackup.Manifest.MissingMaterials)
	}
	var foundConsumer, foundReplica bool
	for _, file := range onlineBackup.Manifest.Files {
		if file.Name == tokArchivePath && file.SHA256 == tokenizerDigest && file.Size == int64(len(tokenizerBody)) {
			foundConsumer = true
		}
		if file.Name == replicaArchivePath && file.SHA256 == tokenizerDigest && file.Size == int64(len(tokenizerBody)) {
			foundReplica = true
		}
	}
	if !foundConsumer || !foundReplica {
		t.Fatalf("online backup did not archive fetched tokenizer (consumer=%v replica=%v)", foundConsumer, foundReplica)
	}
	if _, err := os.Lstat(member1TokPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("backup mutated member 1 live dataDir: %v", err)
	}

	// 2. Member 0 stalls past the backup fetch deadline: BackupCluster still
	// succeeds, omits the tokenizer, and reports MATERIAL_NOT_ON_THIS_MEMBER.
	f.setIntercept(func(member int, w http.ResponseWriter, r *http.Request) bool {
		if member == 0 && strings.HasPrefix(r.URL.Path, materialReplicaPath+"/"+tokenizerDigest) {
			<-r.Context().Done()
			return true
		}
		return false
	})
	stalledBackup, err := BackupCluster(ctx, Config{DataDir: f.dataDirs[1]}, ClusterBackupOptions{
		Dir:     t.TempDir(),
		Timeout: 2 * time.Second,
	})
	f.setIntercept(nil)
	if err != nil {
		t.Fatalf("backup on member 1 when holder stalls past deadline: %v", err)
	}
	wantMissing := ClusterBackupMissingMaterial{
		Class: string(MaterialBenchmarkInput),
		Key:   tokenizerDigest,
		Code:  messages.ErrorMaterialNotOnThisMember,
	}
	if !slices.Equal(stalledBackup.Manifest.MissingMaterials, []ClusterBackupMissingMaterial{wantMissing}) {
		t.Fatalf("stalled backup missing_materials = %+v, want [%+v]", stalledBackup.Manifest.MissingMaterials, wantMissing)
	}
	for _, file := range stalledBackup.Manifest.Files {
		if file.Name == tokArchivePath {
			t.Fatalf("stalled backup unexpectedly included %s", tokArchivePath)
		}
	}

	// 3. Member 0 is stopped completely (quorum remains on members 1 and 2):
	// BackupCluster on member 1 succeeds, omits the tokenizer, and reports it.
	f.closeMember(t, 0)
	offlineBackup, err := BackupCluster(ctx, Config{DataDir: f.dataDirs[1]}, ClusterBackupOptions{
		Dir:     t.TempDir(),
		Timeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("backup on member 1 while holder member 0 is stopped: %v", err)
	}
	if !slices.Equal(offlineBackup.Manifest.MissingMaterials, []ClusterBackupMissingMaterial{wantMissing}) {
		t.Fatalf("offline backup missing_materials = %+v, want [%+v]", offlineBackup.Manifest.MissingMaterials, wantMissing)
	}
	for _, file := range offlineBackup.Manifest.Files {
		if file.Name == tokArchivePath {
			t.Fatalf("offline backup unexpectedly included %s", tokArchivePath)
		}
	}
	inspected, err := InspectClusterBackup(offlineBackup.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(inspected.Manifest.MissingMaterials, []ClusterBackupMissingMaterial{wantMissing}) {
		t.Fatalf("inspected offline backup missing_materials = %+v, want [%+v]", inspected.Manifest.MissingMaterials, wantMissing)
	}

	// 4. Stop the remaining members and restore member 1 from the archive that
	// lacks the tokenizer: restore succeeds (does not refuse for missing
	// data-tier files).
	f.closeMember(t, 1)
	f.closeMember(t, 2)

	restoredDir := filepath.Join(t.TempDir(), "restored")
	if _, err := RestoreClusterMember(ctx, Config{DataDir: restoredDir}, offlineBackup.Path, ClusterRestoreOptions{Timeout: 120 * time.Second}); err != nil {
		t.Fatalf("restore from archive missing data-tier tokenizer: %v", err)
	}
	restoredTokPath := filepath.Join(restoredDir, "benchmark-artifacts", tokName)
	if _, err := os.Lstat(restoredTokPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("restored member should not have tokenizer before backfill: %v", err)
	}

	// 5. Reopen the restored member and verify background completion backfills
	// the missing tokenizer once a holder answers with its bytes.
	reopened, err := store.OpenRuntime(ctx, filepath.Join(restoredDir, "gpuworks.db"), bus.New(), store.ReplicatedBackend())
	if err != nil {
		t.Fatalf("reopen restored member: %v", err)
	}
	defer func() {
		if err := reopened.Close(); err != nil {
			t.Error(err)
		}
	}()
	route, ok := reopened.ClusterSessionRoute()
	if !ok {
		t.Fatal("restored member has no live cluster session route")
	}

	// Simulate a holder returning with the tokenizer bytes: record its replica
	// hint and verify completion fetches and installs the file to the consumer
	// path on the restored member.
	holderMemberID := route.ID + 1
	holderReplicaPath := filepath.Join(f.dataDirs[0], "material-replicas", tokenizerDigest[:2], tokenizerDigest)
	if err := reopened.RecordLocalMaterialReplicaReference(ctx, tokenizerDigest, holderMemberID, holderReplicaPath); err != nil {
		t.Fatalf("record returning holder replica hint: %v", err)
	}
	var completion materialCompletion
	res, err := completion.completeMaterials(ctx, materialCompletionIO{
		dataDir: restoredDir,
		st:      reopened,
		self:    route.ID,
		fetch: func(fetchCtx context.Context, item materialsync.Item) (string, error) {
			if item.Class != MaterialBenchmarkInput || item.Key != tokenizerDigest {
				return "", errors.New("unexpected fetch item")
			}
			rec, err := localMaterialReceiver(restoredDir, route.ID)
			if err != nil {
				return "", err
			}
			if _, err := rec.receive(fetchCtx, item.Key, bytes.NewReader(tokenizerBody)); err != nil {
				return "", err
			}
			return filepath.Join(rec.root, item.Key[:2], item.Key), nil
		},
	})
	if err != nil {
		t.Fatalf("completion backfill on restored member: %v", err)
	}
	if len(res.Missing) != 0 || res.Steps[materialsync.StepFetch] != 1 {
		t.Fatalf("completion result steps=%v missing=%+v, want 1 fetched and 0 missing", res.Steps, res.Missing)
	}
	gotBody, err := os.ReadFile(restoredTokPath)
	if err != nil || !bytes.Equal(gotBody, tokenizerBody) {
		t.Fatalf("backfilled tokenizer = %q, %v; want %q", gotBody, err, tokenizerBody)
	}
}

// ADR 0148, GWKS-1195: restoreClusterImage still refuses with
// ErrClusterRestoreRefused when a trust-root file (master.key) is missing from
// the staged member data directory.
func TestRestoreClusterImageRefusesMissingTrustRoot(t *testing.T) {
	member := newInvitedClusterMember(t)
	ctx, cancel := context.WithTimeout(t.Context(), 120*time.Second)
	defer cancel()

	backup, err := BackupCluster(ctx, member.cfg, ClusterBackupOptions{Dir: t.TempDir(), Timeout: 60 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	member.stop(t)

	stage := t.TempDir()
	unpacked := filepath.Join(stage, "unpacked")
	data := filepath.Join(stage, "data")
	if err := os.MkdirAll(unpacked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := readClusterBackup(backup.Path, unpacked); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(unpacked, enrollmentDirectory), filepath.Join(data, enrollmentDirectory)); err != nil {
		t.Fatal(err)
	}
	// Deliberately omit master.key from data so the trust-root inventory fails.
	expected := store.ClusterIdentity{
		ClusterID:     backup.Manifest.ClusterID,
		CAFingerprint: backup.Manifest.CAFingerprint,
		Protocol:      backup.Manifest.Protocol,
	}
	_, _, _, err = restoreClusterImage(
		ctx,
		filepath.Join(stage, "single", "gpuworks.db.dqlite"),
		"gpuworks.db",
		filepath.Join(unpacked, filepath.FromSlash(clusterBackupDatabaseName)),
		expected,
		backup.Manifest.MemberKey,
		data,
		member.cfg.DataDir,
		map[string]string{},
		1,
	)
	if !errors.Is(err, ErrClusterRestoreRefused) || !strings.Contains(err.Error(), "master.key") {
		t.Fatalf("restoreClusterImage without master.key = %v, want %v naming master.key", err, ErrClusterRestoreRefused)
	}
}

// ADR 0148, GWKS-1195: covers catalog-package peer fetch & offline omission,
// local canonical-copy fallback when the consumer path is absent, and an
// unresolved tokenizer prefix gap.
func TestClusterBackupDataTierPackageLocalCopyAndGap(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	f := newBackupDataTierClusterFixture(t, ctx)

	// 1. Install a catalog package only on member 0 and register it in DB.
	pkgCache0, err := packages.New(filepath.Join(f.dataDirs[0], "catalog-packages"))
	if err != nil {
		t.Fatal(err)
	}
	pkgArchive, err := seed.Archive()
	if err != nil {
		t.Fatal(err)
	}
	pkgDigest, _, err := pkgCache0.PutArchive(bytes.NewReader(pkgArchive))
	if err != nil {
		t.Fatal(err)
	}
	if err := f.stores[0].DB().Create(&store.InferenceModel{ModelID: "backup-pkg-model", PackageDigest: pkgDigest}).Error; err != nil {
		t.Fatal(err)
	}
	// Let member 0's holder know the wanted set includes the package so it serves it.
	var wanted materialWanted
	if err := f.stores[0].WithMaterialReadTx(ctx, func(tx *store.MaterialReadTx) error {
		var deriveErr error
		wanted, deriveErr = materialWantedAt(ctx, tx)
		return deriveErr
	}); err != nil {
		t.Fatal(err)
	}
	f.receivers[0].holders.rememberWanted(wanted)

	// 2. Seed an offline image whose consumer file is absent on member 1,
	//    but whose verified canonical copy IS present in member 1's material-replicas/.
	offlineBytes := []byte("canonical-only offline image bytes")
	offlineDigest := tokenizerDigestOf(offlineBytes)
	if err := f.stores[0].DB().Create(&store.Image{
		ImageRef:          "canonical:offline",
		OfflineBlobPath:   "canonical-offline.tar",
		OfflineBlobSHA256: offlineDigest,
		OfflineBlobBytes:  int64(len(offlineBytes)),
	}).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := f.receivers[1].receive(ctx, offlineDigest, bytes.NewReader(offlineBytes)); err != nil {
		t.Fatal(err)
	}

	// 3. Seed an unresolved tokenizer prefix (no holder index row anywhere).
	unresolvedPrefix := "0123456789abcdef"
	unresolvedRun := store.BenchmarkRun{
		TenantID:     store.DefaultTenantID,
		Name:         "unresolved-tokenizer-gap",
		LoadOrigin:   "server",
		TokenizerRef: "artifact://tokenizer-" + unresolvedPrefix + ".json",
		State:        "pending",
	}
	if _, err := f.stores[0].InTenant(store.DefaultTenantID).CreateBenchmarkRun(&unresolvedRun, store.BenchmarkConflictStart); err != nil {
		t.Fatal(err)
	}

	// Online peer 0 serves the package; member 1 resolves offline image from
	// local canonical copy; only the unresolved tokenizer gap is missing.
	onlineBackup, err := BackupCluster(ctx, Config{DataDir: f.dataDirs[1]}, ClusterBackupOptions{
		Dir:     t.TempDir(),
		Timeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("backup with online package + local canonical copy + unresolved gap: %v", err)
	}
	wantGap := ClusterBackupMissingMaterial{
		Class: string(MaterialBenchmarkInput),
		Key:   unresolvedPrefix,
		Code:  messages.ErrorMaterialNotOnThisMember,
	}
	if !slices.Equal(onlineBackup.Manifest.MissingMaterials, []ClusterBackupMissingMaterial{wantGap}) {
		t.Fatalf("online backup missing_materials = %+v, want [%+v]", onlineBackup.Manifest.MissingMaterials, wantGap)
	}
	var hasPkgFile, hasOfflineFile bool
	for _, file := range onlineBackup.Manifest.Files {
		if strings.HasPrefix(file.Name, "data/catalog-packages/"+pkgDigest+"/") {
			hasPkgFile = true
		}
		if file.Name == "data/images/canonical-offline.tar" && file.SHA256 == offlineDigest {
			hasOfflineFile = true
		}
	}
	if !hasPkgFile || !hasOfflineFile {
		t.Fatalf("expected fetched package (%v) and local-canonical offline image (%v) in archive", hasPkgFile, hasOfflineFile)
	}

	// Stop member 0: now the catalog package cannot be fetched either and is
	// reported alongside the unresolved tokenizer gap.
	f.closeMember(t, 0)
	offlineBackup, err := BackupCluster(ctx, Config{DataDir: f.dataDirs[1]}, ClusterBackupOptions{
		Dir:     t.TempDir(),
		Timeout: 60 * time.Second,
	})
	if err != nil {
		t.Fatalf("backup with offline package holder: %v", err)
	}
	wantBoth := []ClusterBackupMissingMaterial{
		wantGap,
		{Class: string(MaterialCatalogPackage), Key: pkgDigest, Code: messages.ErrorMaterialNotOnThisMember},
	}
	if !slices.Equal(offlineBackup.Manifest.MissingMaterials, wantBoth) {
		t.Fatalf("offline backup missing_materials = %+v, want %+v", offlineBackup.Manifest.MissingMaterials, wantBoth)
	}
}

// Regression tests for review findings on GWKS-1195:
//   - Two wanted items sharing one digest fetch from the holder only once and
//     reuse the fetched scratch copy for the second archive path.
//   - Cancelling the parent ctx aborts clusterBackupPrepareDataMaterials with
//     context.Canceled instead of silently omitting items.
//   - clusterBackupRemotePeers uses store.BindClusterMembersDetailed, binding
//     by member ID first and excluding revoked admissions.
func TestClusterBackupDataTierDeduplicatesFetchAndHonorsParentCancel(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 180*time.Second)
	defer cancel()
	f := newBackupDataTierClusterFixture(t, ctx)

	sharedBytes := []byte("shared offline image payload for two refs")
	sharedDigest := tokenizerDigestOf(sharedBytes)
	for _, img := range []store.Image{
		{ImageRef: "dup:a", OfflineBlobPath: "dup-a.tar", OfflineBlobSHA256: sharedDigest, OfflineBlobBytes: int64(len(sharedBytes))},
		{ImageRef: "dup:b", OfflineBlobPath: "dup-b.tar", OfflineBlobSHA256: sharedDigest, OfflineBlobBytes: int64(len(sharedBytes))},
	} {
		if err := f.stores[0].DB().Create(&img).Error; err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.receivers[0].receive(ctx, sharedDigest, bytes.NewReader(sharedBytes)); err != nil {
		t.Fatal(err)
	}
	f.receivers[0].holders.recordHeld(sharedDigest, time.Now())
	if err := f.stores[0].RecordLocalMaterialReplicaReference(ctx, sharedDigest, f.databases[0].ID, filepath.Join(f.receivers[0].root, sharedDigest[:2], sharedDigest)); err != nil {
		t.Fatal(err)
	}

	var fetchCalls atomic.Int32
	f.setIntercept(func(member int, w http.ResponseWriter, r *http.Request) bool {
		if member == 0 && r.URL.Path == materialReplicaPath+"/"+sharedDigest {
			fetchCalls.Add(1)
		}
		return false
	})
	backup, err := BackupCluster(ctx, Config{DataDir: f.dataDirs[1]}, ClusterBackupOptions{
		Dir:     t.TempDir(),
		Timeout: 60 * time.Second,
	})
	f.setIntercept(nil)
	if err != nil {
		t.Fatalf("backup with duplicate wanted digest: %v", err)
	}
	if len(backup.Manifest.MissingMaterials) != 0 {
		t.Fatalf("missing_materials = %+v, want empty", backup.Manifest.MissingMaterials)
	}
	if got := fetchCalls.Load(); got != 1 {
		t.Fatalf("holder fetch count for duplicate digest = %d, want 1", got)
	}
	var gotA, gotB bool
	for _, file := range backup.Manifest.Files {
		if file.Name == "data/images/dup-a.tar" && file.SHA256 == sharedDigest {
			gotA = true
		}
		if file.Name == "data/images/dup-b.tar" && file.SHA256 == sharedDigest {
			gotB = true
		}
	}
	if !gotA || !gotB {
		t.Fatalf("archive missing deduplicated entries (dup-a=%v dup-b=%v)", gotA, gotB)
	}

	// Verify parent context cancellation aborts preparation cleanly (does not
	// turn cancellation into a silent MissingMaterials omission).
	cancelCtx, cancelParent := context.WithCancel(ctx)
	f.setIntercept(func(member int, w http.ResponseWriter, r *http.Request) bool {
		if member == 0 && r.URL.Path == materialReplicaPath+"/"+sharedDigest {
			cancelParent()
			<-r.Context().Done()
			return true
		}
		return false
	})
	_, err = BackupCluster(cancelCtx, Config{DataDir: f.dataDirs[1]}, ClusterBackupOptions{
		Dir:     t.TempDir(),
		Timeout: 60 * time.Second,
	})
	f.setIntercept(nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("backup with canceled parent ctx = %v, want %v", err, context.Canceled)
	}

	// Verify clusterBackupRemotePeers uses BindClusterMembersDetailed: binds by
	// MemberID and excludes a revoked admission.
	members, err := f.databases[1].Members(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.stores[0].DB().Exec("UPDATE cluster_admissions SET member_id = ? WHERE key_fingerprint = ?", int64(f.databases[0].ID), f.keys[0]).Error; err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := f.stores[0].DB().Exec("UPDATE cluster_admissions SET revoked_at = ? WHERE key_fingerprint = ?", now, f.keys[2]).Error; err != nil {
		t.Fatal(err)
	}
	selfID, peers, err := clusterBackupRemotePeers(ctx, f.stores[1], f.clusterID, f.keys[1], members)
	if err != nil {
		t.Fatalf("clusterBackupRemotePeers: %v", err)
	}
	if selfID != f.databases[1].ID {
		t.Fatalf("selfID = %d, want %d", selfID, f.databases[1].ID)
	}
	if len(peers) != 1 || peers[0].ID != f.databases[0].ID || peers[0].KeyFingerprint != f.keys[0] {
		t.Fatalf("bound remote peers = %+v, want only non-revoked member 0 (%d)", peers, f.databases[0].ID)
	}
}
