import { Outlet, useLocation, useNavigate } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { Button } from "../components/ui/button";
import { useConsoleActions } from "../extensions/featureAccess";
import { useConsoleNavGroups } from "../extensions/shell";
import { isNavItemAllowed, navGroups, navItemForPath } from "../navigation";
import { Result } from "../ui-kit/Result";
import { Spinner } from "../ui-kit/Spinner";
import { firstPageOf } from "./FirstPage";

// Only matched core routes use this layout, so a path with no page can
// still reach the 404 even when its first segment names a core section.
export default function CoreRouteGuard() {
  const { pathname } = useLocation();
  const { manifest } = useConsoleActions();
  const { t } = useTranslation("common");
  const match = navItemForPath(pathname, navGroups);
  if (!match) return <Outlet />;

  // Community pages also wait for the first action list. Mounting during
  // that read would let a page issue requests before we know it is allowed.
  // The manifest deadline releases the wait even if the read hangs.
  if (manifest.state === "pending") return <Spinner label={t("consoleExtension.loading")} />;
  // With an unread manifest, read pages report their own errors and the
  // tenants page keeps its existing 404 until tenants.manage is granted.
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
