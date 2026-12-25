import { useEffect, useMemo, useRef, useState } from "react";
import { Alert, Button, DatePicker, Form, Popconfirm, Select, Space, Switch, Table, Tag, Typography, message } from "antd";
import { DownloadOutlined } from "@ant-design/icons";
import dayjs, { type Dayjs } from "dayjs";
import { useTranslation } from "react-i18next";
import { api, usePolling } from "../../api";
import { apiErrorText, productMessageText } from "../../apiError";
import { CheckStatusBadge } from "../../checkStatus";
import { useIsAdmin } from "../../components/useIsAdmin";
import { formatBytes } from "../../format";
import { nodeDisplayName } from "../../nodeDisplay";
import { diagnosticsBundleDownloadURL, type DiagnosticsBundle, type DiagnosticsBundleItem, type DiagnosticsSuggestedScope } from "../../diagnosticsApi";
import { HelpTip } from "../../ui-kit/HelpTip";
import { Notice } from "../../ui-kit/Notice";
import { DiagnosticsBundleScopeNotice, ScopeTagList } from "./DiagnosticsBundleScope";
import { Badge as ZeronBadge } from "../../components/ui/badge";
import { Button as ZeronButton } from "../../components/ui/button";
import SettingsSection from "./SettingsSection";

const { Paragraph } = Typography;

// The windows offered besides a custom range, in hours.
const WINDOW_HOURS = [1, 6, 24];

function when(iso?: string): string {
  return iso ? dayjs(iso).format("YYYY-MM-DD HH:mm:ss") : "—";
}

function stateColor(state: string) {
  return state === "ready" ? "success" : state === "running" ? "processing" : state === "failed" ? "error" : "default";
}

function sameNumbers(a: number[], b: number[]): boolean {
  return a.length === b.length && a.every((v, i) => v === b[i]);
}

function sameStrings(a: string[], b: string[]): boolean {
  return a.length === b.length && a.every((v, i) => v === b[i]);
}

/**
 * DiagnosticsBundleCard collects the installation's logs, debug sessions and
 * the related records into one archive to download and send to support.
 */
export default function DiagnosticsBundleCard() {
  const { t } = useTranslation("settings");
  const { t: tCommon } = useTranslation("common");
  const isAdmin = useIsAdmin();
  const bundles = usePolling(() => api.diagnosticsBundles(), 5000);
  const deployments = usePolling(() => api.deployments(), 60000);
  const nodes = usePolling(() => api.nodes(), 60000);
  const [chosenWindow, setWindowChoice] = useState<string>();
  const [range, setRange] = useState<[Dayjs, Dayjs] | null>(null);
  const [deploymentIDs, setDeploymentIDs] = useState<number[]>([]);
  const [nodeUUIDs, setNodeUUIDs] = useState<string[]>([]);
  const [doctor, setDoctor] = useState(true);
  const [busy, setBusy] = useState(false);
  const scopeInitialized = useRef(false);

  const limits = bundles.data?.limits;
  const windowChoice = chosenWindow ?? String((limits?.default_window_seconds ?? 86400) / 3600);
  const [suggested, setSuggested] = useState<DiagnosticsSuggestedScope>();
  const hasSuggested = Boolean(suggested && (suggested.deployment_ids.length > 0 || suggested.node_uuids.length > 0));
  const silent = bundles.data?.unavailable_members ?? [];
  const clustered = (bundles.data?.bundles ?? []).some((b) => b.member);
  const running = (bundles.data?.bundles ?? []).some((b) => b.state === "running");

  // Asked once when the card opens. Without an answer nothing is pre-selected,
  // and the confirmation says what an empty selection collects.
  useEffect(() => {
    let alive = true;
    api.diagnosticsSuggestedScope().then((scope) => {
      if (!alive || !scope) return;
      setSuggested(scope);
      if (scopeInitialized.current) return;
      scopeInitialized.current = true;
      setDeploymentIDs(scope.deployment_ids);
      setNodeUUIDs(scope.node_uuids);
    }, () => undefined);
    return () => { alive = false; };
  }, []);

  const deploymentNameByID = useMemo(() => {
    const map = new Map<number, string>();
    for (const d of deployments.data?.items ?? []) {
      map.set(d.id, d.name);
    }
    return map;
  }, [deployments.data]);

  const nodeNameByUUID = useMemo(() => {
    const map = new Map<string, string>();
    for (const n of nodes.data?.items ?? []) {
      map.set(n.uuid, nodeDisplayName(n));
    }
    return map;
  }, [nodes.data]);

  const usingSuggested = Boolean(
    hasSuggested &&
    suggested &&
    sameNumbers(deploymentIDs, suggested.deployment_ids) &&
    sameStrings(nodeUUIDs, suggested.node_uuids),
  );
  const scopeEmpty = deploymentIDs.length === 0 && nodeUUIDs.length === 0;
  const suggestedHours = Math.max(1, Math.round((suggested?.window_seconds ?? 86400) / 3600));

  const applySuggested = () => {
    if (!suggested) return;
    scopeInitialized.current = true;
    setDeploymentIDs(suggested.deployment_ids);
    setNodeUUIDs(suggested.node_uuids);
  };

  const clearScope = () => {
    scopeInitialized.current = true;
    setDeploymentIDs([]);
    setNodeUUIDs([]);
  };

  const start = async () => {
    let from: string | undefined;
    let to: string | undefined;
    if (windowChoice === "custom") {
      if (!range) {
        message.error(t("diagnostics.bundle.rangeRequired"));
        return;
      }
      [from, to] = [range[0].toISOString(), range[1].toISOString()];
    } else {
      const end = dayjs();
      [from, to] = [end.subtract(Number(windowChoice), "hour").toISOString(), end.toISOString()];
    }
    setBusy(true);
    try {
      await api.startDiagnosticsBundle({ from: from.replace(/\.\d+Z$/, "Z"), to: to.replace(/\.\d+Z$/, "Z"), deployment_ids: deploymentIDs, node_uuids: nodeUUIDs, doctor });
      message.success(t("diagnostics.bundle.started"));
      await bundles.refresh();
    } catch (error) {
      message.error(apiErrorText(tCommon, error));
    } finally {
      setBusy(false);
    }
  };

  const failure = (b: DiagnosticsBundle) => (b.code ? productMessageText(tCommon, { code: b.code, message: b.error ?? "" }) : b.error || "—");
  const itemNote = (item: DiagnosticsBundleItem) => item.code ? <>
    {productMessageText(tCommon, { code: item.code, params: item.params, message: item.message ?? "" })}
    {item.evidence && <>{" "}<Typography.Text code>{item.evidence}</Typography.Text></>}
  </> : null;

  const renderScopeCell = (b: DiagnosticsBundle) => {
    const depCount = b.deployment_ids?.length ?? 0;
    const nodeCount = b.node_uuids?.length ?? 0;
    const instCount = b.instance_uuids?.length ?? 0;
    if (depCount === 0 && nodeCount === 0 && instCount === 0) {
      return <ZeronBadge size="sm" color="orange">{t("diagnostics.bundle.scopeServerOnly")}</ZeronBadge>;
    }
    return <span className="whitespace-nowrap">{t("diagnostics.bundle.scopeCounts", { deployments: depCount, nodes: nodeCount })}</span>;
  };

  const renderExpandedScope = (b: DiagnosticsBundle) => {
    const depNames = (b.deployment_ids ?? []).map((id) => deploymentNameByID.get(id) ?? `#${id}`);
    const nodeNames = (b.node_uuids ?? []).map((uuid) => nodeNameByUUID.get(uuid) ?? uuid.slice(0, 12));
    if (depNames.length === 0 && nodeNames.length === 0) {
      return <DiagnosticsBundleScopeNotice label={t("diagnostics.bundle.scopeServerOnly")} />;
    }
    return (
      <div className="mb-2">
        <ScopeTagList label={t("diagnostics.bundle.scopeDeploymentsLabel", { count: depNames.length })} names={depNames} />
        <ScopeTagList label={t("diagnostics.bundle.scopeNodesLabel", { count: nodeNames.length })} names={nodeNames} />
      </div>
    );
  };

  return (
    <SettingsSection title={t("diagnostics.bundle.title")}>
      <Paragraph type="secondary">{t("diagnostics.bundle.description", { days: limits?.keep_days ?? 7 })} <HelpTip content={t("diagnostics.bundle.descriptionHelp")} /></Paragraph>
      {bundles.error && <Alert type="error" showIcon message={apiErrorText(tCommon, bundles.error)} style={{ marginBottom: 12 }} />}
      {silent.length > 0 && <div style={{ marginBottom: 12 }}><Notice tone="warning" title={t("diagnostics.bundle.unavailableMembers", { members: silent.join(", ") })} /></div>}
      <Form layout="vertical" disabled={!isAdmin}>
        <Space wrap size={16} align="start">
          <Form.Item label={t("diagnostics.bundle.window")}>
            <Select
              aria-label={t("diagnostics.bundle.window")}
              style={{ width: 180 }}
              value={windowChoice}
              onChange={setWindowChoice}
              options={[
                ...WINDOW_HOURS.map((h) => ({ value: String(h), label: t("diagnostics.bundle.lastHours", { count: h }) })),
                { value: "custom", label: t("diagnostics.bundle.custom") },
              ]}
            />
          </Form.Item>
          {windowChoice === "custom" && (
            <Form.Item label={t("diagnostics.bundle.range")}>
              <DatePicker.RangePicker showTime value={range} onChange={(v) => setRange(v && v[0] && v[1] ? [v[0], v[1]] : null)} />
            </Form.Item>
          )}
          <Form.Item label={t("diagnostics.bundle.doctor")} extra={t("diagnostics.bundle.doctorHelp")}>
            <Switch aria-label={t("diagnostics.bundle.doctor")} checked={doctor} onChange={setDoctor} />
          </Form.Item>
        </Space>
        <Form.Item label={t("diagnostics.bundle.deployments")} extra={t("diagnostics.bundle.deploymentsHelp")}>
          <Select
            mode="multiple"
            maxTagCount="responsive"
            aria-label={t("diagnostics.bundle.deployments")}
            value={deploymentIDs}
            onChange={(vals) => { scopeInitialized.current = true; setDeploymentIDs(vals); }}
            optionFilterProp="label"
            options={(deployments.data?.items ?? []).map((d) => ({ value: d.id, label: d.name }))}
          />
        </Form.Item>
        <Form.Item label={t("diagnostics.bundle.nodes")} extra={t("diagnostics.bundle.nodesHelp", { max: limits?.max_nodes ?? 64 })}>
          <Select
            mode="multiple"
            maxTagCount="responsive"
            aria-label={t("diagnostics.bundle.nodes")}
            value={nodeUUIDs}
            onChange={(vals) => { scopeInitialized.current = true; setNodeUUIDs(vals); }}
            optionFilterProp="label"
            options={(nodes.data?.items ?? []).map((n) => ({ value: n.uuid, label: nodeDisplayName(n) }))}
          />
        </Form.Item>
        {(hasSuggested || !scopeEmpty) && (
          <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
            <span className="text-caption text-fg-muted">
              {usingSuggested && suggested
                ? t(
                    suggested.failed_deployment_ids.length > 0
                      ? "diagnostics.bundle.suggestedFailedHint"
                      : "diagnostics.bundle.suggestedActiveHint",
                    { hours: suggestedHours },
                  )
                : null}
            </span>
            <div className="flex items-center gap-2">
              {hasSuggested && !usingSuggested && (
                <ZeronButton size="xs" variant="secondary" onClick={applySuggested} disabled={!isAdmin}>
                  {t("diagnostics.bundle.useSuggested")}
                </ZeronButton>
              )}
              {!scopeEmpty && (
                <ZeronButton size="xs" variant="tertiary" onClick={clearScope} disabled={!isAdmin}>
                  {t("diagnostics.bundle.clearScope")}
                </ZeronButton>
              )}
            </div>
          </div>
        )}
        <Popconfirm
          title={scopeEmpty ? t("diagnostics.bundle.startConfirmEmpty") : t("diagnostics.bundle.startConfirm")}
          onConfirm={start}
          disabled={!isAdmin || running}
        >
          <Button type="primary" loading={busy || running}>{running ? t("diagnostics.bundle.running") : t("diagnostics.bundle.start")}</Button>
        </Popconfirm>
      </Form>
      <Table<DiagnosticsBundle>
        style={{ marginTop: 16 }}
        size="small"
        rowKey="id"
        loading={bundles.loading && !bundles.data}
        dataSource={bundles.data?.bundles ?? []}
        locale={{ emptyText: t("diagnostics.bundle.empty") }}
        pagination={false}
        expandable={{
          expandedRowRender: (b) => (
            <div>
              {renderExpandedScope(b)}
              {b.items_omitted ? (
                <span>{t("diagnostics.bundle.itemsOmitted", { member: b.member })}</span>
              ) : (
                <Table<DiagnosticsBundleItem>
                  size="small"
                  rowKey="path"
                  pagination={false}
                  dataSource={b.items}
                  columns={[
                    { title: t("diagnostics.bundle.item"), dataIndex: "path" },
                    { title: t("diagnostics.bundle.state"), render: (_, it) => <CheckStatusBadge status={it.status} /> },
                    { title: t("diagnostics.bundle.size"), render: (_, it) => formatBytes(it.bytes) },
                    { title: t("diagnostics.bundle.note"), render: (_, it) => itemNote(it) },
                  ]}
                />
              )}
            </div>
          ),
        }}
        columns={[
          { title: t("diagnostics.bundle.createdAt"), render: (_, b) => `${when(b.created_at)} · ${b.requested_by || "—"}` },
          { title: t("diagnostics.bundle.window"), render: (_, b) => `${when(b.from)} – ${when(b.to)}` },
          { title: t("diagnostics.bundle.scope"), render: (_, b) => renderScopeCell(b) },
          ...(clustered ? [{ title: t("diagnostics.bundle.member"), render: (_: unknown, b: DiagnosticsBundle) => b.member || "—" }] : []),
          { title: t("diagnostics.bundle.state"), render: (_, b) => <Tag color={stateColor(b.state)}>{t(`diagnostics.bundle.bundleState.${b.state}`)}</Tag> },
          { title: t("diagnostics.bundle.size"), render: (_, b) => (b.state === "ready" ? formatBytes(b.size_bytes) : failure(b)) },
          {
            title: "",
            render: (_, b) =>
              b.state === "ready" ? (
                <Button icon={<DownloadOutlined />} href={diagnosticsBundleDownloadURL(b.id)} aria-label={t("diagnostics.bundle.download")}>
                  {t("diagnostics.bundle.download")}
                </Button>
              ) : null,
          },
        ]}
      />
    </SettingsSection>
  );
}
