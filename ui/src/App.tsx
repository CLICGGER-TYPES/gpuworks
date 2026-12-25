import { FeedbackHost } from "./ui-kit/feedback";
import { Button } from "@/components/ui/button";
import { Tooltip } from "@/components/ui/tooltip";
import { SidebarProvider } from "@/components/ui/sidebar";
import AppSidebar from "./app/AppSidebar";
import ConsoleBanners, { ConsoleTopBanners } from "./app/ConsoleBanners";
import ChangeStreamNotice from "./app/ChangeStreamNotice";
import LeaderChangeNotice from "./app/LeaderChangeNotice";
import ConsoleManifestWait from "./app/ConsoleManifestWait";
import CoreRouteGuard from "./app/CoreRouteGuard";
import { analyticsTabAction } from "./pages/analytics/types";
import { deploymentQuery } from "./pages/deploy/deploymentQuery";
import FirstPage, { LandingCorrection } from "./app/FirstPage";
import { lazyPage } from "./app/lazyPage";
import { ConsoleIcon } from "./ui-kit/consoleIcons";
import { Spinner } from "./ui-kit/Spinner";

const AssistantIcon = ConsoleIcon.assistant;
import UpdateNotice from "./components/UpdateNotice";
import NoticeBell from "./components/NoticeBell";
import AssistantPanel from "./assistant/AssistantPanel";
import { AssistantProvider, useAssistant } from "./assistant/AssistantContext";
import { Navigate, Route, Routes, useLocation, useNavigate, useParams } from "react-router-dom";
import { Suspense, useCallback, useState } from "react";
import { useTranslation } from "react-i18next";
import SessionBoundary from "./components/SessionBoundary";
import ClusterUpgradeBoundary from "./components/ClusterUpgradeScreen";
import UserMenu from "./components/UserMenu";
import { StorageDetailRedirect } from "./pages/storage/storageLinks";
import { NetworkDetailRedirect } from "./pages/networks/networkLinks";
import AppErrorBoundary from "./components/AppErrorBoundary";
import { signOutPlayground } from "./pages/playground/conversations/useConversations";
import LanguageSwitcher from "./components/LanguageSwitcher";
import { BrandMark, useBranding, useDocumentBranding } from "./branding";
import { extensionRoutes } from "./extensions";
import { ExtensionHeaderItems, ExtensionRoutePage } from "./extensions/shell";
import "./pages/evaluations/agenticWorkload.css";
import "./pages/inferenceTemplateFlat.css";
import "./pages/networks/topology/networkTopology.css";
import "./pages/inferenceTemplateOrganizationCatalog.css";
import "./components/detail/detailDrawer.css";
import "./pages/nodes/nodeDetail.css";
import "./pages/dashboard.css";
// Shared by the deploy page and the PD scale dialog of a deployment detail,
// which can open before the lazily loaded deploy page.
import "./pages/deploy/deployNodeCard.css";
import "./pages/scheduling/scheduling.css";
import "./pages/batches/batches.css";
import "./pages/settings/settingsLayout.css";
import "./pages/scheduling/heatmap.css";
import "./pages/playground/playground.css";

// Each page is its own chunk: the shell paints and the first page asks for
// its data without downloading and parsing every other page with it.
const NodesPage = lazyPage(() => import("./pages/NodesPage"));
const DashboardPage = lazyPage(() => import("./pages/DashboardPage"));
const MonitorPage = lazyPage(() => import("./pages/monitor/MonitorPage"));
const ServiceMonitorPage = lazyPage(() => import("./pages/monitor/ServiceMonitorPage"));
const AnalyticsPage = lazyPage(() => import("./pages/analytics/AnalyticsPage"));
const ModelsPage = lazyPage(() => import("./pages/ModelsPage"));
const InferenceTemplatesPage = lazyPage(() => import("./pages/InferenceTemplatesPage"));
const CommunityImportPage = lazyPage(() => import("./pages/inferenceTemplates/CommunityImportPage"));
const InferenceTemplateDetailPage = lazyPage(() => import("./pages/InferenceTemplateDetailPage"));
const DeployPage = lazyPage(() => import("./pages/DeployPage"));
const DeploymentsPage = lazyPage(() => import("./pages/DeploymentsPage"));
const SchedulingPage = lazyPage(() => import("./pages/SchedulingPage"));
const BatchesPage = lazyPage(() => import("./pages/BatchesPage"));
const EvaluationsPage = lazyPage(() => import("./pages/EvaluationsPage"));
const EvaluationDetailPage = lazyPage(() => import("./pages/evaluations/EvaluationDetailPage"));
const EvaluationComparePage = lazyPage(() => import("./pages/evaluations/EvaluationComparePage"));
const APIKeysPage = lazyPage(() => import("./pages/APIKeysPage"));
const CloudProvidersPage = lazyPage(() => import("./pages/CloudProvidersPage"));
const SettingsPage = lazyPage(() => import("./pages/SettingsPage"));
const LogsPage = lazyPage(() => import("./pages/LogsPage"));
const NotFoundPage = lazyPage(() => import("./pages/NotFoundPage"));
const TenantsPage = lazyPage(() => import("./pages/TenantsPage"));
const ImagesPage = lazyPage(() => import("./pages/ImagesPage"));
const StoragePage = lazyPage(() => import("./pages/StoragePage"));
const NetworksPage = lazyPage(() => import("./pages/networks/NetworksPage"));
const NetworkTopologyGuide = lazyPage(() => import("./pages/networks/topology/NetworkTopologyGuide"));
const GPUPage = lazyPage(() => import("./pages/GPUPage"));
const TerminalPage = lazyPage(() => import("./pages/TerminalPage"));
const PlaygroundPage = lazyPage(() => import("./pages/playground/PlaygroundPage"));


export default function App() {
  const navigate = useNavigate();
  // After signing out, a tenant's user lands on their tenant's sign-in page,
  // the path /auth/me gave; the default tenant's /login keeps the address.
  const signedOut = useCallback((signInPath?: string) => {
    signOutPlayground();
    // The default tenant's page is where the console already goes; only a
    // path of this console is followed.
    if (signInPath && signInPath !== "/login" && signInPath.startsWith("/") && !signInPath.startsWith("//")) navigate(signInPath, { replace: true });
  }, [navigate]);
  return (
    <ClusterUpgradeBoundary>
      <FeedbackHost />
      <SessionBoundary onLogout={signedOut}>
        {(logout) => <AppErrorBoundary>
          <Routes>
            <Route path="/login" element={<Navigate to="/" replace />} />
            <Route path="/t/:slug/login" element={<Navigate to="/" replace />} />
            {/* The terminal uses the full viewport and shares the session gate. */}
            <Route element={<CoreRouteGuard action="nodes.terminal" />}>
              <Route path="/nodes/:uuid/terminal" element={<Suspense fallback={<PageLoading />}><TerminalPage /></Suspense>} />
            </Route>
            <Route path="*" element={<AuthenticatedShell onLogout={logout} />} />
          </Routes>
        </AppErrorBoundary>}
      </SessionBoundary>
    </ClusterUpgradeBoundary>
  );
}

/** Sends the old /ai-store/ai-model address to /models, keeping its query (?detail=). */
function ModelsAlias() {
  const { search } = useLocation();
  return <Navigate replace to={`/models${search}`} />;
}

function DeployRouteGuard() {
  const { search } = useLocation();
  const { queryEditID } = deploymentQuery(search);
  return <CoreRouteGuard action={queryEditID ? "deployments.update" : "deployments.create"} />;
}

function AnalyticsRouteGuard() {
  const { tab } = useParams();
  return <CoreRouteGuard action={analyticsTabAction(tab)} />;
}

function AuthenticatedShell({ onLogout }: { onLogout: () => Promise<void> }) {
  const branding = useBranding();
  useDocumentBranding(branding);
  const [navCollapsed, setNavCollapsed] = useState(readNavCollapsed);
  const setNavOpen = (open: boolean) => {
    setNavCollapsed(!open);
    writeNavCollapsed(!open);
  };

  return (
    <AssistantProvider>
    <div className="app-shell">
      <ConsoleTopBanners />
      <header className="app-header">
        <div className="app-header-start">
          <Brand title={branding.consoleTitle} />
        </div>
        <div className="app-header-actions">
          <UpdateNotice />
          <NoticeBell />
          <ExtensionHeaderItems />
          <AssistantHeaderButton />
          <LanguageSwitcher light />
          <UserMenu onLogout={onLogout} />
        </div>
      </header>
      <SidebarProvider open={!navCollapsed} onOpenChange={setNavOpen} breakpointBehavior="collapse">
      <div className="app-body">
        <AppSidebar />
        <main className="app-content"><div className="app-page">
          <ChangeStreamNotice />
          <LeaderChangeNotice />
          <ConsoleBanners />
          <LandingCorrection />
          <ConsoleManifestWait>
          <Suspense fallback={<PageLoading />}>
          <Routes>
            <Route path="/" element={<FirstPage />} />
            <Route path="/login" element={<FirstPage />} />
            <Route path="/t/:slug/login" element={<FirstPage />} />
            {/* The private cloud page became the external platforms list, opened on private clouds. */}
            <Route path="/zstack" element={<Navigate to="/providers?category=private_cloud" replace />} />
            {/* The Kubernetes page became part of the external platforms list, opened on what connects Kubernetes. */}
            <Route path="/kubernetes" element={<Navigate to="/providers?resource=kubernetes" replace />} />
            <Route path="/community/import" element={<CommunityImportPage />} />
            {/* The old models address: same page, so the menu and its breadcrumb follow /models. */}
            <Route path="/ai-store/ai-model" element={<ModelsAlias />} />
            <Route element={<CoreRouteGuard action="monitor.read" />}>
              <Route path="/monitor/d/:id" element={<ServiceMonitorPage />} />
            </Route>
            <Route element={<AnalyticsRouteGuard />}>
              <Route path="/analytics/:tab?" element={<AnalyticsPage />} />
            </Route>
            <Route element={<DeployRouteGuard />}>
              <Route path="/deploy" element={<DeployPage />} />
            </Route>
            <Route element={<CoreRouteGuard />}>
              <Route path="/dashboard" element={<DashboardPage />} />
              <Route path="/monitor" element={<MonitorPage />} />
              <Route path="/nodes" element={<NodesPage />} />
              <Route path="/gpus" element={<GPUPage />} />
              <Route path="/providers" element={<CloudProvidersPage />} />
              <Route path="/models" element={<ModelsPage />} />
              <Route path="/inference-templates" element={<InferenceTemplatesPage />} />
              <Route path="/inference-templates/*" element={<InferenceTemplateDetailPage />} />
              <Route path="/images" element={<ImagesPage />} />
              <Route path="/storage" element={<StoragePage />} />
              <Route path="/storage/:id" element={<StorageDetailRedirect />} />
              <Route path="/networks" element={<NetworksPage />} />
              <Route path="/networks/guide" element={<NetworkTopologyGuide />} />
              <Route path="/networks/:id" element={<NetworkDetailRedirect />} />
              <Route path="/deployments" element={<DeploymentsPage />} />
              <Route path="/scheduling" element={<SchedulingPage />} />
              <Route path="/batches" element={<BatchesPage />} />
              <Route path="/playground/*" element={<PlaygroundPage />} />
              <Route path="/evaluations" element={<EvaluationsPage />} />
              <Route path="/evaluations/compare" element={<EvaluationComparePage />} />
              <Route path="/evaluations/:id" element={<EvaluationDetailPage />} />
              <Route path="/apikeys" element={<APIKeysPage />} />
              <Route path="/logs" element={<LogsPage />} />
              <Route path="/settings" element={<SettingsPage />} />
              <Route path="/tenants" element={<TenantsPage />} />
            </Route>
            {/* Console extensions' pages (ui/src/extensions); none in the community build. */}
            {extensionRoutes().map((route) => (
              <Route key={route.path} path={route.path} element={<ExtensionRoutePage route={route} notFound={<NotFoundPage />} />} />
            ))}
            <Route path="*" element={<NotFoundPage />} />
          </Routes>
          </Suspense>
          </ConsoleManifestWait>
        </div></main>
      </div>
      </SidebarProvider>
      <AssistantPanel />
    </div>
    </AssistantProvider>
  );
}

// PageLoading stands in the content area while a page's chunk arrives, as an
// extension's page does while its module loads.
function PageLoading() {
  const { t } = useTranslation("common");
  return <Spinner label={t("consoleExtension.loading")} />;
}

// AssistantHeaderButton opens the resident assistant from any page (also ⌘I / Ctrl+I).
function AssistantHeaderButton() {
  const { t } = useTranslation("ai");
  const { open, setOpen } = useAssistant();
  return (
    <Tooltip content={t("panel.headerTooltip")}>
      {/* The one header button with a label and a hairline border (ui-guidelines 9.1b). */}
      <Button variant="secondary" size="md" leadingIcon={AssistantIcon} onClick={() => setOpen(!open)} aria-label={t("title")} aria-pressed={open}>
        <span className="app-header-user">{t("title")}</span>
      </Button>
    </Tooltip>
  );
}

// Brand is the logo, followed by the top bar title when one is set.
function Brand({ title = "" }: { title?: string }) {
  const { productName, logo } = useBranding();
  return (
    <div className="app-brand">
      <BrandMark logo={logo} label={productName} />
      {title && <span className="app-brand-sep" aria-hidden="true" />}
      {title && <span className="app-brand-name">{title}</span>}
    </div>
  );
}

// The collapsed menu is a per-browser preference, like the language.
const navCollapsedKey = "gpuworks.navCollapsed";

function readNavCollapsed() {
  try {
    return localStorage.getItem(navCollapsedKey) === "1";
  } catch {
    return false;
  }
}

function writeNavCollapsed(collapsed: boolean) {
  try {
    localStorage.setItem(navCollapsedKey, collapsed ? "1" : "0");
  } catch {
    // Storage blocked: the choice lasts until reload.
  }
}
