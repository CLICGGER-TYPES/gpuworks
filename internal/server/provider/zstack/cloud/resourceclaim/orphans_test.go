package resourceclaim

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"gpuworks.ai/gpuworks/internal/proto"
	"gpuworks.ai/gpuworks/internal/server/auth"
	"gpuworks.ai/gpuworks/internal/server/bus"
	"gpuworks.ai/gpuworks/internal/server/provider"
	"gpuworks.ai/gpuworks/internal/server/provider/zstack/cloud/inventory"
	"gpuworks.ai/gpuworks/internal/server/store"
	cloudstore "gpuworks.ai/gpuworks/internal/server/store/zstack/cloud"
	"gpuworks.ai/gpuworks/internal/testenv/memdb"
)

// cloudGPUTestDriver is a Cloud that keeps one host's GPUs and applies the
// state changes it is sent, as the Cloud API does: a write that disables a GPU
// is what a later query and inspection report.
type cloudGPUTestDriver struct {
	leaseInspectorTestDriver
	name     string
	gpus     map[string]*inventory.CloudGPU
	writes   []ResourceMutation
	writeErr error
}

func (d *cloudGPUTestDriver) Name() string { return d.name }

func (d *cloudGPUTestDriver) QueryHostResources(_ context.Context, _ provider.Credentials, hostID string, gpuIDs []string) (inventory.CloudResource, error) {
	out := inventory.CloudResource{ExternalID: hostID}
	for _, id := range gpuIDs {
		if gpu, ok := d.gpus[id]; ok {
			out.GPUs = append(out.GPUs, *gpu)
		}
	}
	return out, nil
}

func (d *cloudGPUTestDriver) InspectResource(_ context.Context, _ provider.Credentials, mutation ResourceMutation) (ResourceObservation, error) {
	gpu, ok := d.gpus[mutation.ResourceID]
	if !ok {
		return ResourceObservation{}, fmt.Errorf("GPU %s not found", mutation.ResourceID)
	}
	return ResourceObservation{ResourceType: "gpu", ResourceID: gpu.ExternalID, State: gpu.State, Description: gpu.Description}, nil
}

func (d *cloudGPUTestDriver) ApplyResourceMutation(_ context.Context, _ provider.Credentials, mutation ResourceMutation) error {
	if d.writeErr != nil {
		return d.writeErr
	}
	gpu, ok := d.gpus[mutation.ResourceID]
	if !ok {
		return fmt.Errorf("GPU %s not found", mutation.ResourceID)
	}
	d.writes = append(d.writes, mutation)
	gpu.State = mutation.DesiredState
	if mutation.Description != nil {
		gpu.Description = *mutation.Description
	}
	return nil
}

type orphanFixture struct {
	st      *store.Store
	cloud   *cloudstore.Store
	driver  *cloudGPUTestDriver
	service *Service
	host    cloudstore.CloudHost
	node    store.Node
	now     time.Time
}

func newOrphanFixture(t *testing.T) *orphanFixture {
	t.Helper()
	driver := &cloudGPUTestDriver{name: "orphan-lease-test-" + strings.ReplaceAll(t.Name(), "/", "-"), gpus: map[string]*inventory.CloudGPU{
		"gpu-3": {ExternalID: "gpu-3", State: "Enabled", Allocation: "Unallocated"},
	}}
	provider.Register(driver)
	st, err := store.Open(memdb.DSN(t, strings.ReplaceAll(t.Name(), "/", "-")), bus.New())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	box, err := auth.NewSecretbox("cloud-orphan-lease-test")
	if err != nil {
		t.Fatal(err)
	}
	creds, _ := json.Marshal(provider.Credentials{Endpoint: "http://cloud.example", PublicKey: "test-access-key", PrivateKey: "test-access-secret"})
	cipher, err := box.Encrypt(creds)
	if err != nil {
		t.Fatal(err)
	}
	p, err := st.CreateProvider(&store.Provider{Name: "cloud", Kind: driver.Name(), CredsCipher: cipher})
	if err != nil {
		t.Fatal(err)
	}
	node := store.Node{UUID: "node-1", State: store.NodeStateOnline, ServerURL: "https://gw.example:8800"}
	if err := st.DB().Create(&node).Error; err != nil {
		t.Fatal(err)
	}
	cloud := cloudstore.New(st.DB())
	if err := cloud.SaveCloudHostSnapshot(cloudstore.CloudHost{ProviderID: p.ID, ExternalID: "host-1", NodeUUID: node.UUID}); err != nil {
		t.Fatal(err)
	}
	host, err := cloud.CloudHostByNodeUUID(node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	f := &orphanFixture{st: st, cloud: cloud, driver: driver, host: *host, node: node, now: time.Date(2026, 11, 30, 6, 0, 0, 0, time.UTC)}
	f.service = New(testNodeStore{st: st}, cloud, provider.NewService(st, box))
	f.service.now = func() time.Time { return f.now }
	return f
}

// reserve reserves gpu-3 for instanceUUID, as BeforeCreate does.
func (f *orphanFixture) reserve(instanceUUID string) ([]cloudstore.CloudResourceLease, error) {
	return f.service.ReserveCloudResources(context.Background(), f.node.UUID, instanceUUID, instanceUUID,
		[]ResourceMutation{{ResourceType: "gpu", ResourceID: "gpu-3", DesiredState: "Disabled"}})
}

// backdate moves a lease's creation back, as if it were reserved that long ago.
func (f *orphanFixture) backdate(t *testing.T, leaseID uint, age time.Duration) {
	t.Helper()
	if err := f.st.DB().Model(&cloudstore.CloudResourceLease{}).Where("id = ?", leaseID).Update("created_at", f.now.Add(-age)).Error; err != nil {
		t.Fatal(err)
	}
}

func (f *orphanFixture) leaseState(t *testing.T, id uint) string {
	t.Helper()
	lease, err := f.cloud.CloudResourceLeaseByID(id)
	if err != nil {
		t.Fatal(err)
	}
	return lease.State
}

// A deployment force-deleted on a Cloud node loses its instance rows without
// the controller's release, so its lease outlives it. Seen on a release
// environment: every later deployment pinned to the card failed its
// reservation ("no longer matches its resource leases"), with no event, for
// days. The next reservation releases the orphan and takes the card.
func TestReservationReleasesLeaseOfRemovedInstance(t *testing.T) {
	f := newOrphanFixture(t)
	gone, err := f.reserve("removed-instance")
	if err != nil || len(gone) != 1 {
		t.Fatalf("first reservation = %+v, %v", gone, err)
	}
	// The Cloud shows the card back in use by nobody, as on the release
	// environment where the orphaned lease was still reserved.
	f.driver.gpus["gpu-3"].State = "Enabled"
	f.backdate(t, gone[0].ID, orphanLeaseGrace+time.Minute)

	leases, err := f.reserve("new-instance")
	if err != nil {
		t.Fatalf("reservation after the instance was removed: %v", err)
	}
	if len(leases) != 1 || leases[0].InstanceUUID != "new-instance" || leases[0].State != cloudstore.CloudLeaseReserved {
		t.Fatalf("new lease = %+v", leases)
	}
	if got := f.leaseState(t, gone[0].ID); got != cloudstore.CloudLeaseReleased {
		t.Fatalf("orphaned lease state = %q, want released", got)
	}
	if gpu := f.driver.gpus["gpu-3"]; gpu.State != "Disabled" {
		t.Fatalf("Cloud GPU after the new reservation = %+v, want Disabled", gpu)
	}
}

// Without the reclaim the same sequence is the field failure; this pins what
// the reclaim is for, so removing it fails here and not only on a site.
func TestReservationStillRefusesLeaseOfLiveInstance(t *testing.T) {
	f := newOrphanFixture(t)
	held, err := f.reserve("live-instance")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.st.DB().Create(&store.Instance{TenantID: store.DefaultTenantID, NodeID: f.node.ID, UUID: "live-instance", State: proto.InstRunning}).Error; err != nil {
		t.Fatal(err)
	}
	f.driver.gpus["gpu-3"].State = "Enabled"
	f.backdate(t, held[0].ID, orphanLeaseGrace+time.Minute)

	_, err = f.reserve("new-instance")
	if err == nil || !strings.Contains(err.Error(), "no longer matches its resource leases") {
		t.Fatalf("reservation over a live instance's lease = %v, want the lease conflict", err)
	}
	if got := f.leaseState(t, held[0].ID); got != cloudstore.CloudLeaseReserved {
		t.Fatalf("live instance's lease state = %q, want reserved", got)
	}
}

// A reservation is written before its instance row, so a young lease without
// a row may belong to an instance still being created: it is left alone.
func TestReservationKeepsYoungLeaseWithoutInstanceRow(t *testing.T) {
	f := newOrphanFixture(t)
	young, err := f.reserve("being-created")
	if err != nil {
		t.Fatal(err)
	}
	f.driver.gpus["gpu-3"].State = "Enabled"
	f.backdate(t, young[0].ID, orphanLeaseGrace-time.Minute)

	if _, err := f.reserve("new-instance"); err == nil {
		t.Fatal("a lease younger than the grace was taken over")
	}
	if got := f.leaseState(t, young[0].ID); got != cloudstore.CloudLeaseReserved {
		t.Fatalf("young lease state = %q, want reserved", got)
	}
}

// A pending reservation's outcome on the Cloud is unknown; it stays protected
// whatever its instance.
func TestReservationKeepsPendingLeaseOfRemovedInstance(t *testing.T) {
	f := newOrphanFixture(t)
	pending, err := f.cloud.CreateCloudResourceLease(&cloudstore.CloudResourceLease{
		OperationID: "removed-instance/0", ProviderID: f.host.ProviderID, CloudHostID: f.host.ID, NodeUUID: f.node.UUID,
		InstanceUUID: "removed-instance", ResourceType: "gpu", ResourceID: "gpu-3", Amount: 1, Unit: "device", State: cloudstore.CloudLeaseReservePending,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.backdate(t, pending.ID, 24*time.Hour)

	if _, err := f.reserve("new-instance"); err == nil {
		t.Fatal("a pending reservation was taken over")
	}
	if got := f.leaseState(t, pending.ID); got != cloudstore.CloudLeaseReservePending {
		t.Fatalf("pending lease state = %q, want reserve_pending", got)
	}
}

// A release the Cloud refuses fails this reservation with its cause, writes
// nothing for the new instance, and leaves the orphan release_pending; the
// next reservation resumes that release and takes the card. Nothing else
// resumes a pending release, so judging only settled reservations would lock
// the card for good.
func TestReservationFailsWhenOrphanCannotBeReleasedAndTheNextOneResumes(t *testing.T) {
	f := newOrphanFixture(t)
	gone, err := f.reserve("removed-instance")
	if err != nil {
		t.Fatal(err)
	}
	// The card drifted back to enabled, so the orphan must be released on
	// the Cloud before the card is reserved again.
	f.driver.gpus["gpu-3"].State = "Enabled"
	f.backdate(t, gone[0].ID, orphanLeaseGrace+time.Minute)
	f.driver.writeErr = errors.New("cloud unavailable")
	writes := len(f.driver.writes)

	_, err = f.reserve("new-instance")
	if err == nil || !strings.Contains(err.Error(), "removed instance removed-instance") || !strings.Contains(err.Error(), "cloud unavailable") {
		t.Fatalf("reservation with a failing release = %v", err)
	}
	if len(f.driver.writes) != writes {
		t.Fatalf("Cloud writes after a failed release = %+v", f.driver.writes[writes:])
	}
	if _, err := f.cloud.CloudResourceLeaseByOperation("new-instance/0"); !errors.Is(err, cloudstore.ErrNotFound) {
		t.Fatalf("new lease after a failed release: %v", err)
	}
	if got := f.leaseState(t, gone[0].ID); got != cloudstore.CloudLeaseReleasePending {
		t.Fatalf("orphan after a failed release = %q, want release_pending", got)
	}

	f.driver.writeErr = nil
	leases, err := f.reserve("new-instance")
	if err != nil {
		t.Fatalf("reservation after the Cloud recovered: %v", err)
	}
	if len(leases) != 1 || leases[0].InstanceUUID != "new-instance" || leases[0].State != cloudstore.CloudLeaseReserved {
		t.Fatalf("new lease = %+v", leases)
	}
	if got := f.leaseState(t, gone[0].ID); got != cloudstore.CloudLeaseReleased {
		t.Fatalf("orphan after the resumed release = %q, want released", got)
	}
	if gpu := f.driver.gpus["gpu-3"]; gpu.State != "Disabled" {
		t.Fatalf("Cloud GPU after the new reservation = %+v, want Disabled", gpu)
	}
}

// A node delete removes the node row; the host enrolled again is a new node.
// The orphan's release takes its ownership note from the new node (the note
// names only the server), instead of failing on the missing node and leaving
// the lease pending.
func TestReservationReleasesOrphanOfDeletedNodeAfterReenrollment(t *testing.T) {
	f := newOrphanFixture(t)
	gpu := f.driver.gpus["gpu-3"]
	ownership, err := f.service.gpuOwnershipDescription(f.node.UUID)
	if err != nil {
		t.Fatal(err)
	}
	gpu.State, gpu.Description = "Disabled", ownership
	orphan, err := f.cloud.CreateCloudResourceLease(&cloudstore.CloudResourceLease{
		OperationID: "removed-instance/0", ProviderID: f.host.ProviderID, CloudHostID: f.host.ID, NodeUUID: "deleted-node",
		InstanceUUID: "removed-instance", ResourceType: "gpu", ResourceID: "gpu-3", Amount: 1, Unit: "device", State: cloudstore.CloudLeaseReserved,
	})
	if err != nil {
		t.Fatal(err)
	}
	f.backdate(t, orphan.ID, orphanLeaseGrace+time.Minute)

	leases, err := f.reserve("new-instance")
	if err != nil {
		t.Fatalf("reservation after the node was deleted and enrolled again: %v", err)
	}
	if len(leases) != 1 || leases[0].NodeUUID != f.node.UUID || leases[0].State != cloudstore.CloudLeaseReserved {
		t.Fatalf("new lease = %+v", leases)
	}
	if got := f.leaseState(t, orphan.ID); got != cloudstore.CloudLeaseReleased {
		t.Fatalf("orphan of the deleted node = %q, want released", got)
	}
	if gpu.State != "Disabled" || gpu.Description != ownership {
		t.Fatalf("Cloud GPU = %+v, want Disabled with one ownership note", gpu)
	}
}

// The usual state after a force delete: the Cloud still shows the card
// disabled under this server's note. The reservation shares the card with the
// orphan as with any holder, writes nothing to the Cloud, and then releases
// the orphan in the ledger. Releasing first would have written the card
// enabled and disabled again, with a window in which the Cloud could give it
// to a virtual machine.
func TestReservationHandsOverOrphanOfCardStillHeldWithoutCloudWrites(t *testing.T) {
	f := newOrphanFixture(t)
	gone, err := f.reserve("removed-instance")
	if err != nil {
		t.Fatal(err)
	}
	f.backdate(t, gone[0].ID, orphanLeaseGrace+time.Minute)
	writes := len(f.driver.writes)

	leases, err := f.reserve("new-instance")
	if err != nil {
		t.Fatalf("reservation of a card still held under this server: %v", err)
	}
	if len(f.driver.writes) != writes {
		t.Fatalf("Cloud writes during the hand-over = %+v, want none", f.driver.writes[writes:])
	}
	if len(leases) != 1 || leases[0].InstanceUUID != "new-instance" || leases[0].State != cloudstore.CloudLeaseReserved {
		t.Fatalf("new lease = %+v", leases)
	}
	if got := f.leaseState(t, gone[0].ID); got != cloudstore.CloudLeaseReleased {
		t.Fatalf("handed-over orphan = %q, want released", got)
	}
	if gpu := f.driver.gpus["gpu-3"]; gpu.State != "Disabled" {
		t.Fatalf("Cloud GPU = %+v, want still Disabled", gpu)
	}
}
