import { listParamValues } from "./listParams";

// The node list's source filter, and where an external platform and its
// nodes link to each other: a node count lands on the nodes it counted, and a
// node's source on the platform's row.

/** The filter value for the nodes added by hand. */
export const NODE_SOURCE_MANUAL = "manual";
/** The filter value for one platform account: the nodes on its instances and of its clusters. */
export const providerSource = (providerID: number) => `provider:${providerID}`;
/** The filter value for the nodes that joined through one cluster entry. */
export const clusterSource = (clusterUUID: string) => `cluster:${clusterUUID}`;

const nodesPath = (source: string) => `/nodes?source=${encodeURIComponent(source)}`;

/** The node list filtered to one platform account's nodes. */
export const platformNodesPath = (providerID: number) => nodesPath(providerSource(providerID));

/** The node list filtered to the nodes that joined through one cluster entry. */
export const kubeClusterNodesPath = (clusterUUID: string) => nodesPath(clusterSource(clusterUUID));

/** The same for a Slurm cluster entry: entries of both kinds share the filter. */
export const slurmClusterNodesPath = kubeClusterNodesPath;

/** The external platforms list with one row opened: an account (with one of its clusters brought into view) or a cluster connected on its own (a Kubernetes one, or a Slurm one when the node's resource says so). */
export function platformPath(row: { provider_id?: number; cluster_uuid?: string; resource?: string }): string {
  if (row.provider_id) return `/providers?open=p${row.provider_id}${row.cluster_uuid ? `&cluster=${encodeURIComponent(row.cluster_uuid)}` : ""}`;
  if (!row.cluster_uuid) return "/providers";
  return `/providers?open=${row.resource === "slurm" ? "s" : "k"}${row.cluster_uuid}`;
}

/** The sources a node list address asks for (?source=a,b), as written: which values are valid is the server's to say (it answers 400 with the value it refused). */
export function nodeSourcesOf(params: URLSearchParams): string[] {
  return listParamValues(params, "source");
}

/** The node states the list is filtered on (?state=offline,online). */
export function nodeStatesOf(params: URLSearchParams): string[] {
  return listParamValues(params, "state");
}

/** The access-address convergence states the list is filtered on (?access_address=downgrade_refused). */
export function nodeAccessAddressOf(params: URLSearchParams): string[] {
  return listParamValues(params, "access_address");
}
