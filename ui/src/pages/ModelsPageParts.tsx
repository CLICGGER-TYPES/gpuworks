import { Badge } from "../components/ui/badge";
import { Card as ZeronCard, CardHeader, CardAction, CardTitle, CardFooter } from "../components/ui/card";
import { useEffect, useRef, useState, type ReactNode } from "react";
import {
  Button,
  Card,
  Descriptions,
  Flex,
  Form,
  Input,
  Modal,
  Popconfirm,
  Select,
  Space,
  Table,
  Tag,
  Tooltip,
  Typography,
  message,
} from "antd";
import {
  CloudDownloadOutlined,
  CopyOutlined,
	DeleteOutlined,
  FolderAddOutlined,
  RocketOutlined,
} from "@ant-design/icons";
import { formatDate } from "../i18n/datetime";
import { useTranslation } from "react-i18next";
import ModelSourceIDField from "./models/ModelSourceIDField";
import {
  api,
  type FSEntry,
  type Model,
  type ModelCore,
} from "../api";
import { isModelFileReady } from "../storageTypes";
import { HelpTip } from "../ui-kit/HelpTip";
import { Notice } from "../ui-kit/Notice";
import { message as feedback } from "../ui-kit/feedback";
import { Checkbox } from "../components/ui/checkbox";
import { directoryRejected, forceableRefusal, localRegistrationErrorText, modelDirFindingsText } from "./models/localRegistrationError";
import AIAssistant from "../components/AIAssistant";
import MarkdownContent from "../components/MarkdownContent";
import { formatBytes } from "../format";
import ModelMetadataRefreshAction from "./models/ModelMetadataRefreshAction";
import { hasUnpinnedLocalCopy } from "./models/unpinnedRevision";
import { ModelFilesSection } from "./models/ModelFilesSection";
import { useLocalStorageChoice } from "./models/useStorages";
export { DownloadModal } from "./models/ModelDownloadModal";
import { inputModalitiesOf, inputModalityTypes, operationLabelKey, operationTypes, operationTypesOf } from "../modelInference";
import type { OperationType } from "../inferenceApi";
import { nodeDisplayName } from "../nodeDisplay";
import { manifestGrants, useConsoleActions } from "../extensions/featureAccess";
import NodePicker from "../nodes/NodePicker";

export const sourceLabel: Record<string, string> = {
  huggingface: "source.huggingface",
  modelscope: "source.modelscope",
  local: "source.local",
  url: "source.url",
};

export function ModelSourceTag({ source, badge = false }: { source: string; badge?: boolean }) {
  const { t } = useTranslation("models");
  const color = source === "huggingface" ? "gold" : source === "modelscope" ? "blue" : source === "url" ? "geekblue" : "default";
  const short = source === "huggingface" ? "HF" : source === "modelscope" ? "MS" : source === "url" ? "URL" : sourceLabel[source] ? t(sourceLabel[source]) : source;
  if (badge) {
    const tone = source === "huggingface" ? "amber" : source === "modelscope" ? "blue" : source === "url" ? "indigo" : "gray";
    return <Badge size="sm" color={tone}>{short}</Badge>;
  }
  return <Tag color={color}>{short}</Tag>;
}

export const modalityLabel: Record<string, { labelKey: string; color: string }> = {
  text: { labelKey: "modality.text", color: "blue" },
  image: { labelKey: "modality.image", color: "magenta" },
  audio: { labelKey: "modality.audio", color: "cyan" },
  video: { labelKey: "modality.video", color: "purple" },
};


export function Modalities({ values, badge = false }: { values?: string[]; badge?: boolean }) {
  const { t } = useTranslation("models");
  if (!values?.length) return <Typography.Text type="secondary">—</Typography.Text>;
  return (
    <Space size={[4, 4]} wrap>
      {values.map((value) => {
        const visual = modalityLabel[value];
        const label = visual ? t(visual.labelKey) : value;
        return badge ? <Badge key={value} size="sm">{label}</Badge> : <Tag key={value} color={visual?.color ?? "default"}>{label}</Tag>;
      })}
    </Space>
  );
}

/** When the model was published at its source: the repository's creation, else its last update. */
export function modelPublishedAt(model: Pick<Model, "origin_created_at" | "origin_updated_at">): string | undefined {
  return model.origin_created_at || model.origin_updated_at;
}

export function modelDate(value?: string): string {
  if (!value) return "—";
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? "—" : formatDate(date);
}

function modelInitial(model: Model): string {
  return (model.name || model.source_id || "M").trim().charAt(0).toUpperCase() || "M";
}

export function ModelLogo({ model, size = "default" }: { model: ModelCore; size?: "default" | "small" }) {
  const [failed, setFailed] = useState(false);
  useEffect(() => setFailed(false), [model.id, model.logo_path]);
  const className = `model-tile-logo${size === "small" ? " model-tile-logo-small" : ""}`;
  return (
    <span className={className} aria-hidden="true">
      {model.logo_path && !failed ? (
        <img src={`/api/v1/models/${model.id}/logo?v=${encodeURIComponent(model.logo_path)}`} alt="" onError={() => setFailed(true)} />
      ) : (
        <span className="model-logo-fallback">{modelInitial(model)}</span>
      )}
    </span>
  );
}

export function ModelTile({
  model,
  canDistribute,
  canDelete,
  canDeploy,
  canAsk,
  onOpen,
  onDownload,
  onCopy,
  onRegisterPath,
	onDelete,
}: {
  model: ModelCore;
  canDistribute: boolean;
  canDelete: boolean;
  canDeploy: boolean;
  canAsk: boolean;
  onOpen: () => void;
  onDownload: () => void;
  onCopy: () => void;
  onRegisterPath: () => void;
	onDelete: () => void;
}) {
  const { t } = useTranslation("models");
  return <ModelTileFrame onOpen={onOpen} name={model.name || model.source_id} logo={<ModelLogo model={model} />}
    tags={<>{operationTypesOf(model.operations).slice(0, 2).map((value) => <Badge size="sm" color="blue" key={value}>{t(operationLabelKey[value])}</Badge>)}
            {inputModalitiesOf(model.input_modalities).slice(0, 2).map((value) => <Badge size="sm" key={value}>{modalityLabel[value] ? t(modalityLabel[value].labelKey) : value}</Badge>)}</>}
    actions={<>{canDeploy && <Tooltip title={t("action.deployInferenceTemplate")}><Button type="text" icon={<RocketOutlined />} onClick={() => location.assign(`/deploy?model=${model.id}`)} aria-label={t("action.deployInferenceTemplate")} /></Tooltip>}
          {canDistribute && model.source !== "local" && <Tooltip title={t("action.downloadToNode")}><Button type="text" icon={<CloudDownloadOutlined />} onClick={onDownload} aria-label={t("action.downloadToNode")} /></Tooltip>}
          {canDistribute && <Tooltip title={t("action.copyTo")}><Button type="text" icon={<CopyOutlined />} onClick={onCopy} aria-label={t("action.copyTo")} /></Tooltip>}
          {canDistribute && <Tooltip title={t("action.registerExistingPath")}><Button type="text" icon={<FolderAddOutlined />} onClick={onRegisterPath} aria-label={t("action.registerNodePath")} /></Tooltip>}
		  {canDelete && <Popconfirm title={t("delete.confirm", { name: model.name || model.source_id })} description={t("delete.tileDescription")} okText={t("action.delete")} cancelText={t("action.cancel")} okButtonProps={{ danger: true }} onConfirm={onDelete}><Tooltip title={t("action.deleteModel")}><Button danger type="text" icon={<DeleteOutlined />} aria-label={t("action.deleteModel")} /></Tooltip></Popconfirm>}
          {canAsk && <AIAssistant task="model.fit" subject={{ kind: "model", id: model.id, label: model.name || model.source_id }} buttonText="" buttonType="link" buttonSize="small" />}</>}
    footer={<><ModelSourceTag source={model.source} badge />
        <span className="model-tile-divider" />
        <span>{model.weight_gib ? `${model.weight_gib.toFixed(1)} GiB` : t("unknownSize")}</span>
        <span className="model-tile-divider" />
        <span>{modelDate(model.created_at)}</span></>} />;
}

export function ModelTileFrame({name, logo, tags, actions, footer, onOpen}: {
  name: string; logo: ReactNode; tags: ReactNode; actions: ReactNode; footer: ReactNode; onOpen?: () => void;
}) {
  return (
    <ZeronCard className="repository-model-card h-full min-w-0 border border-border-subtle" label={name} onClick={onOpen}>
      <CardHeader>
        <div className="flex min-w-0 items-center gap-3">
          {logo}
          <div className="min-w-0">
            <CardTitle title={name} className="max-w-full break-all">{name}</CardTitle>
            <div className="flex flex-wrap gap-1 text-label text-fg-muted">{tags}</div>
          </div>
        </div>
        <CardAction className="flex flex-wrap items-center justify-end">{actions}</CardAction>
      </CardHeader>
      <CardFooter className="pointer-events-none mt-auto gap-2 text-label text-fg-muted">{footer}</CardFooter>
    </ZeronCard>
  );
}

export function ModelDetailModal({
  model,
  onClose,
  focusFiles,
  onDownload,
  onCopy,
  onRegisterPath,
  onChanged,
}: {
  model: Model | null;
  onClose: () => void;
  /** Scrolls to the files section once the dialog shows (opened from the list's presence cell). */
  focusFiles?: boolean;
  onDownload: (model: Model) => void;
  onCopy: (model: Model) => void;
  onRegisterPath: (model: Model) => void;
  onChanged: (model?: Model) => void;
}) {
  const { t } = useTranslation("models");
  const modelId = model?.id;
  const { actions } = useConsoleActions();
  const canUpdate = actions.has("models.update");
  const canDistribute = actions.has("models.distribute");
  const displayName = model?.name || model?.source_id;
  useEffect(() => {
    if (!focusFiles || modelId == null) return;
    // The dialog body mounts with the open animation; wait a frame for it.
    const timer = setTimeout(() => document.getElementById("model-files")?.scrollIntoView({ block: "start", behavior: "smooth" }), 120);
    return () => clearTimeout(timer);
  }, [focusFiles, modelId]);
  const [selectedOperations, setSelectedOperations] = useState<OperationType[]>([]);
  const [selectedInputModalities, setSelectedInputModalities] = useState<string[]>([]);
  const [savingInferenceConfig, setSavingInferenceConfig] = useState(false);
  // The models list is polled while downloads run, so model.operations and
  // model.input_modalities arrive as fresh array instances on every refresh.
  // Depend on their content, and never overwrite an in-progress edit: only
  // adopt the server value when switching models or when the selection is
  // still the previously loaded (clean) value.
  const serverOperations = operationTypesOf(model?.operations);
  const serverInputModalities = inputModalitiesOf(model?.input_modalities);
  const serverOperationsKey = serverOperations.join(",");
  const serverInputModalitiesKey = serverInputModalities.join(",");
  const loadedInferenceConfig = useRef<{ id?: number; operations: string; inputModalities: string }>({ operations: "", inputModalities: "" });
  useEffect(() => {
    const prev = loadedInferenceConfig.current;
    loadedInferenceConfig.current = { id: model?.id, operations: serverOperationsKey, inputModalities: serverInputModalitiesKey };
    const sameModel = canUpdate && prev.id === model?.id;
    setSelectedOperations((current) => (sameModel && current.join(",") !== prev.operations ? current : serverOperations));
    setSelectedInputModalities((current) => (sameModel && current.join(",") !== prev.inputModalities ? current : serverInputModalities));
    // serverOperations/serverInputModalities are fully described by their keys.
  }, [model?.id, serverOperationsKey, serverInputModalitiesKey, canUpdate]);
  const saveInferenceConfig = async () => {
    if (!model || !canUpdate) return;
    setSavingInferenceConfig(true);
    try {
      const updated = await api.updateModelInferenceConfig(model.id, selectedOperations.map((type) => ({ type })), selectedInputModalities);
      message.success(t("detail.message.inferenceConfigUpdated"));
      onChanged(updated);
    } catch (e) {
      message.error(t("detail.message.inferenceConfigFailed", { detail: (e as Error).message }));
    } finally {
      setSavingInferenceConfig(false);
    }
  };

  return (
    <Modal
      title={t("detail.title")}
      open={!!model}
      className="model-detail-modal"
      onCancel={onClose}
      width={848}
      footer={model ? [
        <Button key="close" onClick={onClose}>{t("action.close")}</Button>,
		actions.has("deployments.create") && <Button key="template" icon={<RocketOutlined />} onClick={() => location.assign(`/deploy?model=${model.id}`)}>{t("action.deployInferenceTemplate")}</Button>,
        canDistribute && <Button key="path" icon={<FolderAddOutlined />} onClick={() => onRegisterPath(model)}>{t("action.registerPath")}</Button>,
        canDistribute && <Button key="copy" icon={<CopyOutlined />} onClick={() => onCopy(model)}>{t("action.copyTo")}</Button>,
        canDistribute && model.source !== "local" ? <Button key="download" type="primary" icon={<CloudDownloadOutlined />} onClick={() => onDownload(model)}>{t("action.downloadToNode")}</Button> : null,
      ] : null}
    >
      {model && (
        <>
          <Flex vertical gap={8} className="model-detail-heading">
            <Flex align="center" gap={12}>
              <ModelLogo model={model} />
              <div>
                <Typography.Title level={4}>{displayName}</Typography.Title>
                <Typography.Paragraph type="secondary" title={t("column.sourceID")} style={{ marginBottom: 0 }}>
                  <ModelSourceIDField key={model.id} editable={canUpdate} model={model} onChanged={onChanged} />
                </Typography.Paragraph>
              </div>
            </Flex>
            <Flex gap={8} wrap style={{ alignItems: "last baseline" }}>
              <div className="model-detail-specs">
                <Tag>{t("detail.contextLength")} <span>{model.context_length ? model.context_length.toLocaleString() : t("unrecognized")}</span></Tag>
                <Tag>{t("column.weight")} <span>{model.weight_gib ? `${model.weight_gib.toFixed(1)} GiB` : "—"}</span></Tag>
                <Tag>{t("detail.precision")} <span>{model.precision || t("unrecognized")}</span></Tag>
              </div>
              {canUpdate && model.source !== "local" && (
                <ModelMetadataRefreshAction key={model.id} model={model} onChanged={onChanged} />
              )}
            </Flex>
          </Flex>
          <Descriptions bordered size="small" column={{ xs: 1, sm: 2, md: 2, lg: 2, xl: 2, xxl: 2 }}
            styles={{ label: { paddingInline: 8, whiteSpace: "nowrap" }, content: { paddingInline: 8 } }}>
            <Descriptions.Item label={t("column.source")}>{sourceLabel[model.source] ? t(sourceLabel[model.source]) : model.source}</Descriptions.Item>
            <Descriptions.Item label={t("detail.architecture")}>{model.arch || t("unrecognized")}</Descriptions.Item>
            <Descriptions.Item label={t("detail.originCreatedAt")}>{modelDate(modelPublishedAt(model))}</Descriptions.Item>
            <Descriptions.Item label={t("detail.originUpdatedAt")}>{modelDate(model.origin_updated_at)}</Descriptions.Item>
            <Descriptions.Item label={t("detail.createdAt")}>{modelDate(model.created_at)}</Descriptions.Item>
            <Descriptions.Item label={t("files.count")}>{(model.nodes ?? []).filter((item) => !item.cache && isModelFileReady(item.state)).length + (model.storages ?? []).filter((item) => isModelFileReady(item.state)).length}</Descriptions.Item>
            <Descriptions.Item label={t("detail.requestedRevision")}>
              {model.revision || t("detail.defaultBranch")}
              {hasUnpinnedLocalCopy(model) && <Tooltip title={t("detail.unpinnedHint")}><Tag color="orange" style={{ marginLeft: 8 }}>{t("detail.unpinned")}</Tag></Tooltip>}
            </Descriptions.Item>
          </Descriptions>
          <Form component="div" layout="vertical" className="model-detail-inference-form">
            <Form.Item label={t("column.operations")} htmlFor="model-detail-operations">
              <Select
                id="model-detail-operations"
                mode="multiple"
                aria-label={t("detail.operations")}
                disabled={!canUpdate}
                value={selectedOperations}
                onChange={(values) => setSelectedOperations(values as OperationType[])}
                options={operationTypes.map((value) => ({ value, label: t(operationLabelKey[value]) }))}
                placeholder={t("detail.operationsPlaceholder")}
              />
            </Form.Item>
            <Form.Item label={t("column.inputModalities")} htmlFor="model-detail-modalities">
              <Select
                id="model-detail-modalities"
                mode="multiple"
                aria-label={t("detail.inputModalities")}
                disabled={!canUpdate}
                value={selectedInputModalities}
                onChange={setSelectedInputModalities}
                options={inputModalityTypes.map((value) => ({ value, label: modalityLabel[value] ? t(modalityLabel[value].labelKey) : value }))}
                placeholder={t("detail.inputModalitiesPlaceholder")}
              />
            </Form.Item>
            {canUpdate && <Button loading={savingInferenceConfig} onClick={saveInferenceConfig}>{t("action.save")}</Button>}
          </Form>
        </>
      )}
      {model && <ModelFilesSection model={model} onChanged={onChanged} />}
      {model?.readme && <Card size="small" title="README" style={{ marginTop: 16, maxHeight: 360, overflow: "auto" }}><MarkdownContent content={model.readme} allowHtml /></Card>}
    </Modal>
  );
}

export function RegisterPathModal({ model, onClose, onDone }: { model: Model | null; onClose: () => void; onDone: () => void }) {
  const { t } = useTranslation("models");
  const { manifest } = useConsoleActions();
  const canReadNodes = manifestGrants(manifest, "nodes.read");
  const [nodeUuid, setNodeUuid] = useState<string>();
  const [path, setPath] = useState("");
  const [entries, setEntries] = useState<FSEntry[]>([]);
  const [listing, setListing] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [force, setForce] = useState(false);
  // Why the directory was refused; forcing is offered only when the server
  // says it would register the directory.
  const [problem, setProblem] = useState<{ text: string; rejected: boolean; forceable: boolean } | null>(null);
  const [storageId, setStorageId] = useState<number>();
  const localStorages = useLocalStorageChoice(!!model);
  useEffect(() => { setStorageId(localStorages.defaultId); }, [localStorages.defaultId]);
  const reset = () => { setForce(false); setProblem(null); setNodeUuid(undefined); setPath(""); setEntries([]); setStorageId(localStorages.defaultId); };
  const list = async () => {
    if (!canReadNodes || !nodeUuid || !path) return;
    setListing(true);
    try { const res = await api.nodeFSList(nodeUuid, path); setEntries(res.items); }
    catch (e) { message.error(t("path.listFailed", { detail: (e as Error).message })); }
    finally { setListing(false); }
  };
  const submit = async () => {
    if (!model || !canReadNodes || !nodeUuid || !path) return;
    setSubmitting(true);
    try {
      const result = force ? await api.registerModelPath(model.id, nodeUuid, path, localStorages.choose ? storageId : undefined, true) : await (localStorages.choose && storageId ? api.registerModelPath(model.id, nodeUuid, path, storageId) : api.registerModelPath(model.id, nodeUuid, path));
      if (result?.registration_findings?.length) feedback.warning(<span style={{ whiteSpace: "pre-wrap" }}>{`${t("register.inspectionWarning")}\n${modelDirFindingsText(t, result.registration_findings)}`}</span>, 10);
      message.success(t("path.registered"));
      reset();
      onDone();
    } catch (e) {
      const forceable = forceableRefusal(e);
      setProblem({ text: localRegistrationErrorText(t, e), rejected: directoryRejected(e), forceable });
      if (!forceable) setForce(false);
    } finally {
      setSubmitting(false);
    }
  };
  return <Modal title={t("path.title", { name: model?.name || model?.source_id || "" })} open={!!model} onCancel={() => { reset(); onClose(); }} onOk={submit} confirmLoading={submitting} okText={t(force ? "register.forceConfirm" : "path.register")} cancelText={t("action.cancel")} okButtonProps={{ disabled: !canReadNodes || !nodeUuid || !path }} destroyOnHidden width={680}>
    <Space direction="vertical" size={12} style={{ width: "100%" }}>
      {localStorages.choose && <Select aria-label={t("register.storage")} style={{ width: "100%" }} value={storageId} onChange={setStorageId} options={localStorages.options.map((s) => ({ value: s.id, label: s.name }))} />}
      {canReadNodes && <NodePicker style={{ width: "100%" }} aria-label={t("detail.node")} placeholder={t("register.selectOnlineNode")} value={nodeUuid} onChange={(v) => { setForce(false); setProblem(null); setNodeUuid(Array.isArray(v) ? v[0] : v); setEntries([]); }} filter={{ state: ["online"] }} optionLabel={(n) => `${nodeDisplayName(n)} · ${t("download.gpuCount", { count: n.gpu_count })}`} notFoundContent={t("download.noOnlineNodes")} />}
      <Space.Compact style={{ width: "100%" }}><Input value={path} onChange={(e) => { setForce(false); setProblem(null); setPath(e.target.value); }} placeholder="/models/Qwen/Qwen3-8B" /><Button loading={listing} onClick={list} disabled={!canReadNodes || !nodeUuid || !path}>{t("path.listDirectory")}</Button></Space.Compact>
      {problem && <Notice tone={problem.rejected ? "warning" : "danger"} title={t(problem.rejected ? "register.inspectionWarning" : "register.failedTitle")}><div style={{ whiteSpace: "pre-wrap" }}>{problem.text}</div></Notice>}
      {problem?.forceable && <div className="flex items-center gap-1"><label className="flex items-center gap-2"><Checkbox checked={force} onCheckedChange={setForce} />{t("register.forceDirectory")}</label><HelpTip content={t("register.forceHelp")} /></div>}
      {entries.length > 0 && <Table<FSEntry> rowKey="name" size="small" pagination={false} dataSource={entries} columns={[{ title: t("column.name"), dataIndex: "name", render: (name: string, entry: FSEntry) => (entry.is_dir ? `${name}/` : name) }, { title: t("path.type"), dataIndex: "is_dir", width: 90, render: (isDir: boolean) => t(isDir ? "path.directory" : "path.file") }, { title: t("detail.size"), dataIndex: "size", width: 120, render: (size: number, entry: FSEntry) => (entry.is_dir ? "—" : formatBytes(size)) }]} />}
    </Space>
  </Modal>;
}

