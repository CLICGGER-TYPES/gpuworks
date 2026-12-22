// Fixtures for the external platforms list (ui/src/pages/CloudProvidersPage.tsx)
// and what it is built from, shaped as the server answers: an account carries
// the category, resources and node count the server derives; a kind carries
// its platform type and the resources it connects; a cluster entry carries
// its pools and what the server allows on it; an instance carries the
// actions the server allows on it, and a cloud's cluster its GPU node pools.
import type { CloudProvider, KubeCluster, KubeClusterState, KubeDefaults, ProviderCapabilities, ProviderCategoryInfo, ProviderCluster, ProviderClusterPool, ProviderHPCCluster, ProviderHPCClusterList, ProviderInstance, ProviderKindInfo, ProviderKindList, ProviderList, List } from "../../src/api";
import type { SlurmCluster, SlurmClusterState, SlurmDefaults } from "../../src/slurmApi";
import { list } from "./listPage.ts";

export const capabilities: ProviderCapabilities = {
  can_list_instances: true, can_power_control: true, can_install_agent: true, can_create: false,
  can_delete: false, can_inject_user_data: false, has_pricing: false,
};

// GET /api/v1/providers/kinds: category follows provider.CategoryOf, resources provider.ResourcesOf.
export const aliyunKind: ProviderKindInfo = {
  kind: "aliyun", label: { en: "Alibaba Cloud", zh: "阿里云" }, category: "public_cloud", homepage: "https://www.aliyun.com", capabilities, credential_fields: [],
  server_dial_supported: false, can_list_clusters: true, can_list_hpc_clusters: true,
  resources: [{ type: "vm", product: "ECS" }, { type: "kubernetes", product: "ACK" }, { type: "slurm", product: "E-HPC" }],
};
export const runpodKind: ProviderKindInfo = {
  kind: "runpod", label: { en: "RunPod", zh: "RunPod" }, category: "public_cloud", homepage: "https://www.runpod.io", capabilities, credential_fields: [],
  server_dial_supported: false, resources: [{ type: "container", product: "Pod" }],
};
export const zstackKind: ProviderKindInfo = {
  kind: "zstack", label: { en: "ZStack Cloud", zh: "ZStack Cloud" }, category: "private_cloud", homepage: "https://www.zstack.io", capabilities, credential_fields: [],
  server_dial_supported: true, resources: [{ type: "host" }],
};
export const KINDS = [aliyunKind, runpodKind, zstackKind];

/** The platform type a cluster connected on its own is added and listed as (provider.Categories' kube_cluster entry). */
export const KUBERNETES_CATEGORY: ProviderCategoryInfo = { id: "kubernetes", resources: [{ type: "kubernetes" }], kube_cluster: true, kinds: [] };

/** The platform type a Slurm cluster connected on its own is added and listed as (provider.Categories' slurm entry). */
export const SLURM_CATEGORY: ProviderCategoryInfo = { id: "slurm", resources: [{ type: "slurm" }], cluster_kind: "slurm", kinds: [] };

/**
 * The categories GET /api/v1/providers/kinds answers with, as
 * providerCategories builds them: public then private cloud, each only when a
 * kind is filed under it, then "other" for the kinds filed under none, and the
 * Kubernetes cluster type last; each names its kinds in the order of items.
 */
export function kindCategories(kinds: ProviderKindInfo[]): ProviderCategoryInfo[] {
  const of = (id: string) => kinds.filter((kind) => (kind.category || "other") === id).map((kind) => kind.kind);
  const vendors = ["public_cloud", "private_cloud", "other"].map((id) => ({ id, kinds: of(id) })).filter((category) => category.kinds.length > 0);
  return [...vendors, KUBERNETES_CATEGORY];
}

/** GET /api/v1/providers/kinds: the kinds, and the platform types to offer them under. */
/** The states GET /api/v1/providers's state filter takes, as /providers/kinds sends them (providerListStates). */
export const LIST_STATES = ["valid", "invalid", "active", "pending", "stalled", "revoked"];

export function kindList(kinds: ProviderKindInfo[], categories = kindCategories(kinds)): ProviderKindList {
  return { ...list(kinds), categories, states: LIST_STATES };
}

/**
 * An account as GET /api/v1/providers lists it: the resources are its kind's,
 * in the kind's order, and a kind the fixture does not know connects nothing,
 * as provider.ResourcesOf answers. instance_count is how many instances the
 * last sync found, synced_at when it ran; node_count the compute nodes that
 * joined through it.
 */
export function account(id: number, name: string, kind: string, overrides: Partial<CloudProvider> = {}): CloudProvider {
  const info = KINDS.find((each) => each.kind === kind);
  return {
    id, name, kind, category: info?.category || "public_cloud", state: "valid", instance_count: 0,
    resources: info?.resources ?? [], node_count: 0, synced_at: "2026-11-10T07:55:00Z", created_at: "2026-11-01T08:00:00Z", updated_at: "2026-11-10T08:00:00Z", ...overrides,
  };
}

export const SETUP_COMMAND = "curl -fsSL 'https://gpuworks.example/slurm/setup.sh?token=secret-token' | sudo sh";
export const CHECK_COMMAND = "curl -fsSL 'https://gpuworks.example/slurm/setup.sh?token=secret-token' | sudo sh -s -- --check";
export const UNINSTALL_AGENTS_COMMAND = "curl -fsSL 'https://gpuworks.example/slurm/setup.sh?token=secret-token' | sudo sh -s -- --uninstall-agents";
export const REMOVE_CHECK_COMMAND = "curl -fsSL 'https://gpuworks.example/slurm/setup.sh?token=secret-token' | sudo sh -s -- --remove";

export const APPLY_COMMAND = "kubectl apply -f 'https://gpuworks.example/kube/manifest.yaml?token=secret-token'";
export const VERIFY_COMMAND = "curl -fsSL 'https://gpuworks.example/kube/check.sh?token=secret-token' | bash";

/** Where an entry stands, as kubeClusterState derives it: revoked, stalled, pending until a node joined, else active. */
export function entryState(cluster: Pick<KubeCluster, "revoked" | "stalled" | "cluster_uid">): KubeClusterState {
  if (cluster.revoked) return "revoked";
  if (cluster.stalled) return "stalled";
  return cluster.cluster_uid ? "active" : "pending";
}

/**
 * A cluster entry as GET /api/v1/kube/clusters lists it to an administrator:
 * made by hand unless a source is given. Its joined nodes are counted by the
 * vendor of their cards (each agent reports its own node's), most first. Its
 * state is the server's, derived from the other fields unless given; its
 * category and resources are the Kubernetes platform type's.
 */
export function kubeEntry(overrides: Partial<KubeCluster> = {}): KubeCluster {
  const entry: Omit<KubeCluster, "state"> = {
    id: 1, uuid: "c-1", name: "prod-gpu", namespace: "gpuworks-system", server_url: "https://gpuworks.example",
    state_dir: "/opt/gpuworks", agent_image: "", agent_image_source: "dockerhub", effective_agent_image: "gpuworks/gpuworks-agent:v1",
    node_selector: "nvidia.com/gpu.present=true", runtime_class: "", image_pull_secret: "",
    containerd_socket: "", api_server: "", engine_ports: "40000-42767", idle_return_seconds: 600, priority: 10000, allow_preemption: false,
    cluster_uid: "7f3c2a10-aaaa-bbbb-cccc-0123456789ab", revoked: false, node_count: 3, vendors: [{ vendor: "nvidia", nodes: 3 }],
    created_at: "2026-10-19T08:30:00Z", apply_command: APPLY_COMMAND, verify_command: VERIFY_COMMAND, stalled: false, pool_ids: [], namespace_shared_with: [],
    can_apply: false, can_remove: false, operation_blocked: "no_source",
    category: KUBERNETES_CATEGORY.id, resources: [{ type: "kubernetes" }], ...overrides,
  };
  return { ...entry, state: overrides.state ?? entryState(entry) };
}

/** An entry made from a cluster of an account: it holds node pools and the server may apply to it. */
export function cloudEntry(overrides: Partial<KubeCluster> = {}): KubeCluster {
  return kubeEntry({
    id: 5, uuid: "e-5", name: "ack-gpu", node_selector: "", cluster_uid: "", node_count: 0, vendors: [], pool_ids: ["np-l20"],
    can_apply: true, can_remove: true, operation_blocked: undefined,
    source: { provider_id: 3, provider_name: "ali-prod", provider_kind: "aliyun", cluster_id: "c-gpu" }, ...overrides,
  });
}

/**
 * An instance as GET /api/v1/providers/{id}/instances lists it: a running VM
 * no agent is installed on, reached over one direct SSH connection. The
 * server leaves out the nodes of the account's managed clusters, and says
 * what each instance allows now (provider.InstanceActions).
 */
export function instance(overrides: Partial<ProviderInstance> = {}): ProviderInstance {
  return {
    external_id: "i-uf6train01", name: "train-01", gpu_model: "NVIDIA A10", gpu_count: 1, power: "running", price_per_hr: 0, price_currency: "CNY", region: "cn-shanghai",
    public_ip: "203.0.113.5", ssh_port: 22, ssh_user: "root",
    ssh_connections: [{ id: "direct", type: "direct", label: { en: "Direct", zh: "直连" }, host: "203.0.113.5", port: 22, user: "root", install_supported: true }],
    kind: "vm", node_id: 0, actions: ["power_off", "install"], ...overrides,
  };
}

/**
 * An HPC cluster as GET /api/v1/providers/{id}/hpc-clusters lists it, read live: running, Slurm 22.05.8, two GPU nodes
 * synced, no entry made from it. connectable and can_apply are the server's word, as it derives them (running, Slurm,
 * no entry; and the driver runs commands on the manager node) unless given.
 */
export function hpcCluster(id: string, name: string, overrides: Partial<ProviderHPCCluster> = {}): ProviderHPCCluster {
  const cluster: Omit<ProviderHPCCluster, "connectable" | "can_apply" | "state_tone" | "vendor_state"> = {
    external_id: id, name, region: "cn-shenzhen", scheduler: "slurm", scheduler_version: "22.05.8", state: "running", running: true, gpu_nodes: 2, ...overrides,
  };
  const connectable = !cluster.entry && cluster.running && cluster.scheduler === "slurm";
  // The server's tone for each state (internal/server/provider/hpc_state.go).
  const tone = { running: "success", uninit: "info", creating: "info", initing: "info", exception: "danger" }[cluster.state as string] ?? "neutral";
  const stateReason = {
    uninit: "cluster_starting", creating: "cluster_starting", initing: "cluster_starting", pending: "cluster_pending", exception: "cluster_exception",
    stopping: "cluster_stopped", stopped: "cluster_stopped", releasing: "cluster_releasing", unknown: "cluster_state_unknown",
  }[cluster.state as string] as ProviderHPCCluster["not_connectable_reason"];
  // The server says a cluster with no entry that does not schedule with Slurm cannot be connected at all (a cluster
  // still being created may not name its scheduler yet: then its state says why), and one that is not running yet says why.
  const schedulerKnown = cluster.scheduler !== "" || cluster.running;
  const reasons = cluster.entry ? {}
    : cluster.scheduler !== "slurm" && schedulerKnown ? { unsupported_reason: "scheduler_not_slurm" as const }
      : !cluster.running ? { not_connectable_reason: stateReason } : {};
  return { vendor_state: cluster.state, state_tone: tone as ProviderHPCCluster["state_tone"], ...cluster, ...reasons,
    connectable: overrides.connectable ?? connectable, can_apply: overrides.can_apply ?? connectable };
}

/**
 * GET /api/v1/providers/{id}/hpc-clusters as the server answers it: the clusters
 * and how far the cloud let the account be listed (everything, by default).
 */
export function hpcClusterList(items: ProviderHPCCluster[], over: Partial<ProviderHPCClusterList> = {}): ProviderHPCClusterList {
  return { ...list(items), access: "ok", partial: false, failed_regions: [], listed_at: "2026-11-18T08:00:00Z", refreshing: false, ...over };
}

/** A GPU node pool of a cloud's cluster, held by no entry. */
export const l20Pool: ProviderClusterPool = { id: "np-l20", name: "l20", gpu_model: "NVIDIA L20", gpu_count: 1, nodes: 2, vendor: "nvidia", in_entry: false };

/**
 * A managed cluster as GET /api/v1/providers/{id}/clusters lists it, read live: ready, publicly reachable, one GPU pool, no entry made from it.
 * connectable is the server's word, as it derives it (running, a GPU pool, no entry) unless given.
 */
export function cloudCluster(id: string, name: string, overrides: Partial<ProviderCluster> = {}): ProviderCluster {
  const cluster: Omit<ProviderCluster, "connectable"> = {
    external_id: id, name, region: "cn-shanghai", version: "1.35.7-aliyun.1", type: "ack_managed", type_label: { en: "ACK managed", zh: "ACK 托管版" },
    state: "running", running: true, public_api: true, gpu_pools: [l20Pool], agent_image_source: "dockerhub", ...overrides,
  };
  return { ...cluster, connectable: overrides.connectable ?? (cluster.running && cluster.gpu_pools.length > 0 && !cluster.entry) };
}

/** The same cluster once an entry was made from it: the entry is named and holds the given pools (every pool by default); it can no longer be connected. */
export function connectedCluster(id: string, name: string, entryUUID: string, overrides: Partial<ProviderCluster> = {}, heldPools?: string[]): ProviderCluster {
  const cluster = cloudCluster(id, name, overrides);
  return { ...cluster, connectable: false, entry: { uuid: entryUUID, name }, gpu_pools: cluster.gpu_pools.map((pool) => ({ ...pool, in_entry: heldPools ? heldPools.includes(pool.id) : true })) };
}

// GET /api/v1/kube/defaults.
export const KUBE_DEFAULTS: KubeDefaults = {
  namespace: "gpuworks-system", state_dir: "/opt/gpuworks", engine_ports: "40000-42767", idle_return_seconds: 60, idle_return_keep: -1,
  agent_image: "gpuworks/gpuworks-agent:v1", stalled_after_seconds: 600, agent_image_source: "dockerhub",
  agent_image_sources: [{ id: "dockerhub", image: "gpuworks/gpuworks-agent:v1" }, { id: "swr", image: "swr.example/gpuworks-agent:v1" }],
  priority: 10000, priority_max: 1000000000, allow_preemption: false,
  check_codes: { precheck: ["OK", "IMAGE_PULL_FAILED", "SERVER_UNREACHABLE", "PULL_SECRET_MISSING", "NO_NODE_SELECTED", "NOT_SCHEDULED", "POD_CREATE_FAILED", "CONTAINER_FAILED", "STILL_STARTING", "APPLY_FAILED", "KUBECTL_MISSING", "KUBECTL_FAILED"], verify: ["OK", "IMAGE_PULL_FAILED", "NO_NODE_SELECTED", "NOT_SCHEDULED", "POD_CREATE_FAILED", "CONTAINER_FAILED", "STILL_STARTING", "DAEMONSET_MISSING", "KUBECTL_MISSING", "KUBECTL_FAILED"] },
};

// GET /api/v1/slurm/defaults.
export const SLURM_DEFAULTS: SlurmDefaults = {
  run_as: "root", install_dir: "/var/lib/gpuworks", script_dir: "/opt/gpuworks-slurm",
  idle_return_seconds: 300, idle_return_min_seconds: 1, idle_return_max_seconds: 86400,
  pending_timeout_seconds: 600, pending_timeout_min_seconds: 30, pending_timeout_max_seconds: 86400,
  health_check_interval_seconds: 300, stalled_after_seconds: 600, report_interval_seconds: 600, missing_nodes_limit: 100, quick_tunnel_url: "",
};

/** Where a Slurm entry stands, as slurmClusterState derives it: revoked, stalled, pending until a node enrolled, else active. */
export function slurmState(entry: Pick<SlurmCluster, "revoked" | "stalled" | "slurm_cluster_name">): SlurmClusterState {
  if (entry.revoked) return "revoked";
  if (entry.stalled) return "stalled";
  return entry.slurm_cluster_name ? "active" : "pending";
}

/**
 * A Slurm entry as GET /api/v1/slurm/clusters lists it to an administrator:
 * made by hand unless a source is given, with three joined nodes of four GPU
 * nodes Slurm lists, the fourth never enrolled. The state is the server's,
 * derived from the other fields unless given.
 */
export function slurmEntry(overrides: Partial<SlurmCluster> = {}): SlurmCluster {
  const entry: Omit<SlurmCluster, "state"> = {
    id: 1, uuid: "s-1", name: "hpc-lab", server_url: "https://gpuworks.example", slurm_cluster_name: "lab",
    run_as: "root", account_user: "", install_dir: "/var/lib/gpuworks", script_dir: "/opt/gpuworks-slurm", sbatch_args: "-p gpu",
    idle_return_seconds: 300, pending_timeout_seconds: 600, revoked: false, stalled: false,
    node_count: 3, online_count: 3, slurm_gpu_nodes: 4, missing_count: 1,
    missing_nodes: [{ name: "gpu003", reason: "not_enrolled", slurm_state: "idle" }],
    category: SLURM_CATEGORY.id, resources: [{ type: "slurm" }], created_at: "2026-11-15T08:30:00Z",
    can_apply: false, can_remove: false, operation_blocked: "no_source", delete_with_nodes_allowed: false, delete_with_nodes_blocker: "online",
    setup_command: SETUP_COMMAND, check_command: CHECK_COMMAND, remove_command: REMOVE_CHECK_COMMAND, uninstall_agents_command: UNINSTALL_AGENTS_COMMAND, ...overrides,
  };
  return { ...entry, state: overrides.state ?? slurmState(entry) };
}

/** An entry made from an E-HPC cluster of an account: the platform may set it up itself. */
export function ehpcEntry(overrides: Partial<SlurmCluster> = {}): SlurmCluster {
  return slurmEntry({
    id: 7, uuid: "s-7", name: "ehpc-lab", slurm_cluster_name: "", node_count: 0, slurm_gpu_nodes: 0, missing_count: 0, missing_nodes: [],
    sbatch_args: "", can_apply: true, can_remove: true, operation_blocked: undefined, delete_with_nodes_allowed: true, delete_with_nodes_blocker: "",
    source: { provider_id: 3, provider_name: "ali-prod", provider_kind: "aliyun", provider_cluster_id: "ehpc-sz-1" }, ...overrides,
  });
}

export interface PlatformServer {
  /** How often each list was read. */
  reads: { providers: number; clusters: number };
  /** The state filter each read of GET /api/v1/providers asked for. */
  stateQueries: string[][];
  /** What the lists answer; replace a list with an Error to fail its next reads. */
  providers: CloudProvider[] | Error;
  clusters: KubeCluster[] | Error;
  /** The Slurm entries GET /api/v1/slurm/clusters answers. */
  slurm: SlurmCluster[] | Error;
}

/**
 * Stubs what the page reads on its own: the session, the two lists and the
 * kind schema. The entries are sent as the server sends them to the caller:
 * an administrator's login session gets every command; a viewer gets none,
 * and no remove commands either; an administrator's read or recoverable
 * platform token (`enrollment: false`) gets the remove commands of a
 * Kubernetes entry but none of the commands that carry the enrollment token
 * (the apply and verify commands, a Slurm entry's four). The returned object
 * is live: change its lists and the next read answers with them. `api` is
 * the client under test (imported by the test after its DOM globals exist);
 * the test restores it afterwards.
 */
export function servePlatforms(api: object, options: { providers?: CloudProvider[] | Error; clusters?: KubeCluster[] | Error; slurm?: SlurmCluster[] | Error; kinds?: ProviderKindInfo[] | Error; categories?: ProviderCategoryInfo[]; admin?: boolean; enrollment?: boolean } = {}): PlatformServer {
  const admin = options.admin !== false;
  const enrollment = admin && options.enrollment !== false;
  const server: PlatformServer = { reads: { providers: 0, clusters: 0 }, stateQueries: [], providers: options.providers ?? [], clusters: options.clusters ?? [], slurm: options.slurm ?? [] };
  const kinds = options.kinds ?? KINDS;
  Object.assign(api, {
    me: async () => ({ id: 1, username: admin ? "admin" : "viewer", role: admin ? "admin" : "viewer" }),
    // ?state= as GET /providers answers it: an account is kept in its own state or in the state of a cluster entry
    // connected from it, and standalone_entries names the entries connected on their own in the state.
    providers: async (states: string[] = []): Promise<ProviderList> => {
      server.reads.providers += 1;
      server.stateQueries.push(states);
      if (server.providers instanceof Error) throw server.providers;
      const entries = [...(server.clusters instanceof Error ? [] : server.clusters), ...(server.slurm instanceof Error ? [] : server.slurm)];
      if (!states.length) return list(server.providers);
      return {
        ...list(server.providers.filter((provider) => states.includes(provider.state)
          || entries.some((entry) => entry.source?.provider_id === provider.id && states.includes(entry.state)))),
        standalone_entries: entries.filter((entry) => !entry.source && states.includes(entry.state)).map((entry) => entry.uuid),
      };
    },
    kubeClusters: async (): Promise<List<KubeCluster>> => {
      server.reads.clusters += 1;
      if (server.clusters instanceof Error) throw server.clusters;
      return list(server.clusters.map((cluster) => ({
        ...cluster,
        ...(enrollment ? {} : { apply_command: undefined, verify_command: undefined }),
        ...(admin ? {} : { remove_commands: undefined }),
      })));
    },
    slurmClusters: async (): Promise<List<SlurmCluster>> => {
      if (server.slurm instanceof Error) throw server.slurm;
      return list(server.slurm.map((entry) => enrollment ? entry : { ...entry, setup_command: undefined, check_command: undefined, remove_command: undefined, uninstall_agents_command: undefined }));
    },
    slurmDefaults: async () => SLURM_DEFAULTS,
    providerKinds: async () => {
      if (kinds instanceof Error) throw kinds;
      return kindList(kinds, options.categories);
    },
    // What an opened account reads: no instance synchronized, no managed cluster in the cloud.
    providerInstances: async () => list([]),
    providerClusters: async () => list([]),
    providerHPCClusters: async () => hpcClusterList([]),
    kubeDefaults: async () => KUBE_DEFAULTS,
  });
  return server;
}
