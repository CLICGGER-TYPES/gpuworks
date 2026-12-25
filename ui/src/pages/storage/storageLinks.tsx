import { Link, Navigate, useParams, useSearchParams, type LinkProps } from "react-router-dom";
import { manifestGrants, useConsoleActions } from "../../extensions/featureAccess";

// Storage details include names and IDs even when the linked page is unavailable.
export function StorageResourceLink({ action, ...props }: LinkProps & {
  action: "models.read" | "nodes.read" | "deployments.read";
}) {
  const { manifest } = useConsoleActions();
  return manifestGrants(manifest, action) ? <Link {...props} /> : props.children;
}

// storageDetailPath is where a storage's detail opens: its drawer over the
// storage list, on a tab if one is named.
export function storageDetailPath(id: number | string, tab?: string): string {
  return `/storage?storage=${id}${tab ? `&tab=${encodeURIComponent(tab)}` : ""}`;
}

// StorageDetailRedirect keeps the old detail address (/storage/3?tab=files)
// working: it opens the same storage, on the same tab, in the list's drawer.
export function StorageDetailRedirect() {
  const { id } = useParams();
  const [params] = useSearchParams();
  return <Navigate replace to={storageDetailPath(id ?? "", params.get("tab") ?? undefined)} />;
}
