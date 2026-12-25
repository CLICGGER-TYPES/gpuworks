import { Outlet, useLocation, useNavigate } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { Button } from "../components/ui/button";
import { manifestGrants, useConsoleActions } from "../extensions/featureAccess";
import { useConsoleNavGroups } from "../extensions/shell";
import { isNavItemAllowed, navGroups, navItemForPath } from "../navigation";
import NotFoundPage from "../pages/NotFoundPage";
import { Result } from "../ui-kit/Result";
import { Spinner } from "../ui-kit/Spinner";
import { firstPageOf } from "./FirstPage";

// Only matched core routes use this layout, so a path with no page can
// still reach the 404 even when its first segment names a core section.
export default function CoreRouteGuard({ action }: { action?: string }) {
  const { pathname } = useLocation();
  const { manifest } = useConsoleActions();
  const { t } = useTranslation("common");

  // Community pages also wait for the first action list. Mounting during
  // that read would let a page issue requests before we know it is allowed.
  // The manifest deadline releases the wait even if the read hangs.
  if (manifest.state === "pending") return <Spinner label={t("consoleExtension.loading")} />;
  // Some routes need a different action from the menu entry they highlight.
  if (action) return manifestGrants(manifest, action) ? <Outlet /> : <AccessDenied />;

  const match = navItemForPath(pathname, navGroups);
  if (!match) return <Outlet />;
  // An offered page that the server does not offer is not found, even when
  // its first path segment names a core section. The page also checks this
  // before reading so unread manifests retain the same 404 behavior.
  if (manifest.state === "answered" && match.item.offer && !isNavItemAllowed(match.item, manifest)) return <NotFoundPage />;
  // Read and action pages the server does not offer through their ordinary
  // action rules keep the localized access-denied response.
  if (manifest.state === "answered" && !isNavItemAllowed(match.item, manifest)) return <AccessDenied />;
  return <Outlet />;
}

function AccessDenied() {
  const { t } = useTranslation("routeGuard");
  const groups = useConsoleNavGroups();
  const navigate = useNavigate();
  const firstPage = firstPageOf(groups);

  return (
    <Result
      title={t("title")}
      description={t("description")}
      actions={firstPage ? <Button variant="primary" onClick={() => navigate(firstPage)}>{t("goHome")}</Button> : undefined}
    />
  );
}
