import { useRef, useState } from "react";
import { Alert, Button, Card, Collapse, Descriptions, Form, Input, Modal, Select, message } from "antd";
import { Checkbox } from "../../components/ui/checkbox";
import { useTranslation } from "react-i18next";
import { Link } from "react-router-dom";
import {
  api,
  type LocalModelPreview,
  type RegisteredModel,
  type URLModelPreview,
} from "../../api";
import { Button as ForceButton } from "../../components/ui/button";
import { Notice } from "../../ui-kit/Notice";
import { message as feedback } from "../../ui-kit/feedback";
import { APIError, apiErrorText, productMessageText } from "../../apiError";
import MarkdownContent from "../../components/MarkdownContent";
import { fetchHuggingFaceMetadata } from "../../modelmeta";
import { Modalities } from "../ModelsPageParts";
import { formatBytes } from "../../format";
import { useLocalStorageChoice } from "./useStorages";
import NodePicker from "../../nodes/NodePicker";
import { directoryRejected, forceableRefusal, localRegistrationErrorText, modelDirFindingsText } from "./localRegistrationError";
import { HelpTip } from "../../ui-kit/HelpTip";
import { manifestGrants, useConsoleActions } from "../../extensions/featureAccess";
import { OutboundHostAccess, useOutboundHostAccess } from "../../components/OutboundHostAccess";

// The two-step sources are the ones whose identity cannot be typed from
// memory: a node path and an HTTP directory are both read first and confirmed
// second, so the operator sees what will be registered before anything is
// written.
const previewSources = new Set(["local", "url"]);
// The refusals POST /models lifts with force: true.
const sourceLacksIt = new Set(["MODEL_REPO_NOT_FOUND", "MODEL_REVISION_NOT_FOUND"]);

type RegisterModalProps = {
  open: boolean;
  onClose: () => void;
  onDone: () => void;
  localDirectory?: { node: string; path: string; storageId: number };
  manualSeed?: { source: string; id: string; offline: boolean; revision?: string };
};

export function RegisterModal({ open, onClose, onDone, manualSeed, localDirectory }: RegisterModalProps) {
  const { t, i18n } = useTranslation("models");
  const [form] = Form.useForm();
  const [submitting, setSubmitting] = useState(false);
  const { actions, manifest } = useConsoleActions();
  const canReadNodes = manifestGrants(manifest, "nodes.read");
  const canReadSources = manifestGrants(manifest, "pull.read");
  const fromCatalog = manualSeed?.revision !== undefined;
  const [registrationError, setRegistrationError] = useState("");
  // The site said it has no such repository or revision: the server registers it only when asked to.
  const [refusal, setRefusal] = useState<APIError | null>(null);
  // The identity is already registered: the server names that model, and
  // the dialog offers to open it instead (GWKS-559).
  const [taken, setTaken] = useState<APIError | null>(null);
  const [previewing, setPreviewing] = useState(false);
  const [force, setForce] = useState(false);
  // Why the node directory was refused; forcing is offered only when the
  // server says it would register the directory.
  const [problem, setProblem] = useState<{ text: string; rejected: boolean; forceable: boolean } | null>(null);
  const refuse = (e: unknown) => {
    const forceable = forceableRefusal(e);
    setProblem({ text: localRegistrationErrorText(t, e), rejected: directoryRejected(e), forceable });
    if (!forceable) setForce(false);
  };
  const previewRequest = useRef(0);
  const [preview, setPreview] = useState<LocalModelPreview | null>(null);
  const [urlPreview, setURLPreview] = useState<URLModelPreview | null>(null);
  const source = Form.useWatch("source", form) as string | undefined;
  const directoryURL = Form.useWatch("source_url", form) as string | undefined;
  const canConfigure = actions.has("server.configure");
  const outbound = useOutboundHostAccess([directoryURL ?? ""], open && source === "url" && canConfigure);
  // Which local storage a registered path belongs to is only asked when there
  // is more than one; otherwise the request carries no storage_id, as before.
  const localStorages = useLocalStorageChoice(open && source === "local" && !localDirectory);
  const [storageId, setStorageId] = useState<number>();
  const effectiveStorageId = localDirectory?.storageId ?? (localStorages.choose ? storageId ?? localStorages.defaultId : undefined);
  const parsed = source === "url" ? urlPreview : preview;
  // The server names one catalog repository the directory may be; it is offered, never filled in,
  // and the offer stands until the model ID is changed.
  const [idHintOpen, setIDHintOpen] = useState(false);
  const idHint = source === "local" && idHintOpen ? preview?.source_id_hint : undefined;
  const suggestedID = typeof idHint?.params?.repo === "string" ? idHint.params.repo : "";
  const reset = () => { previewRequest.current++; setForce(false); setProblem(null); form.resetFields(); setRefusal(null); setTaken(null); setPreview(null); setURLPreview(null); setStorageId(undefined); };
  const previewLocal = async () => {
    const values = await form.validateFields(["node_uuid", "path"]);
    const request = ++previewRequest.current;
    setPreviewing(true);
    try {
      const result = await api.previewLocalModel(values.node_uuid, values.path, localDirectory?.storageId);
      if (request !== previewRequest.current) return;
      setProblem(null);
      setPreview(result);
      setIDHintOpen(true);
      form.setFieldsValue({ source_id: result.source_id, name: result.name });
    } catch (e) {
      if (request !== previewRequest.current) return;
      refuse(e);
    } finally {
      setPreviewing(false);
    }
  };
  const previewURL = async () => {
    // A missing directory URL is already reported by the field itself; the
    // parse simply does not start, rather than raising past the button.
    let values: { source_url: string };
    try {
      values = await form.validateFields(["source_url"]);
    } catch {
      return;
    }
    setPreviewing(true);
    try {
      await outbound.authorize();
      const result = await api.previewURLModel(values.source_url);
      setURLPreview(result);
      form.setFieldsValue({ source_url: result.source_url, source_id: result.source_id, name: result.name });
    } catch (e) {
      message.error(t("register.previewFailed", { detail: (e as Error).message }));
    } finally {
      setPreviewing(false);
    }
  };
  const submit = async (forceRepository = false) => {
    // A rejected validation leaves the dialog open on the fields it marked; it is not a failed
    // registration, so it returns without a message and without a request.
    if (submitting || previewing) return;
    const v = await form.validateFields().catch(() => null);
    if (!v) return;
    if (v.source === "local" && !preview && !force) { await previewLocal(); return; }
    if (v.source === "url" && !urlPreview) { await previewURL(); return; }
    setRegistrationError("");
    setRefusal(null);
    setTaken(null);
    setSubmitting(true);
    try {
      let registered: RegisteredModel | undefined;
      if (v.source === "local") registered = await api.registerLocalModel({ ...(force ? { force: true } : {}), ...(localDirectory ? { create_only: true } : {}), node_uuid: v.node_uuid, path: v.path, source_id: v.source_id, name: v.name, ...(effectiveStorageId ? { storage_id: effectiveStorageId } : {}) });
      else if (v.source === "url") {
        await outbound.authorize();
        registered = await api.registerURLModel({ source_url: v.source_url, source_id: v.source_id, name: v.name });
      }
      else {
        let metadata: Awaited<ReturnType<typeof fetchHuggingFaceMetadata>> | undefined;
        if (canReadSources && v.source === "huggingface" && !manualSeed?.offline && !fromCatalog) {
          // Only what the browser really read is sent as browser metadata; when
          // it reads nothing the server reads (and says so if it cannot).
          try {
            metadata = await fetchHuggingFaceMetadata(v.source_id, v.revision || "main");
          } catch {
            metadata = undefined;
          }
        }
        registered = await api.createModel({
          source: v.source,
          source_id: v.source_id,
          // Pin the commit the browser saw when no revision was asked for.
          revision: manualSeed?.revision ?? (v.revision || metadata?.sha || ""),
          name: fromCatalog ? (v.name?.trim() || v.source_id) : v.name,
          readme: metadata?.readme,
          config_raw: metadata?.config_raw,
          weight_bytes: metadata?.weight_bytes,
          logo_data: metadata?.logo_data,
          ...(metadata ? { browser_metadata: true } : {}),
          ...(forceRepository ? { force: true } : {}),
        });
      }
      if (fromCatalog) feedback.success(t("catalog.success", {id:v.source_id}));
      else message.success(t("register.registered"));
      // Registered without metadata: say why (the management node's rules
      // or reach), so the operator knows where to look.
      if (registered?.metadata_notice) message.warning(productMessageText((key, options) => i18n.t(key, { ns: "common", ...options }), registered.metadata_notice), 8);
      if (registered?.registration_findings?.length) feedback.warning(<span style={{ whiteSpace: "pre-wrap" }}>{`${t("register.inspectionWarning")}\n${modelDirFindingsText(t, registered.registration_findings)}`}</span>, 10);
      reset();
      onDone();
    } catch (e) {
      if (e instanceof APIError && e.code === "MODEL_SOURCE_ID_TAKEN" && v.source === "local") {
        form.setFields([{ name: "source_id", errors: [t("register.chooseAnotherID")] }]);
      } else if (e instanceof APIError && sourceLacksIt.has(e.code)) setRefusal(e);
      else if (e instanceof APIError && e.code === "MODEL_ALREADY_REGISTERED" && typeof e.params?.id === "number") setTaken(e);
      else if (fromCatalog) setRegistrationError((e as Error).message || t("catalog.tryLater"));
      else if (v.source === "local") refuse(e);
      else message.error(t("register.failed", { detail: (e as Error).message }));
    } finally {
      setSubmitting(false);
    }
  };
  const okText = source === "local" && force ? t("register.forceConfirm") : t(previewSources.has(source ?? "") && !parsed ? "register.parsePreview" : "register.confirm");
  return <Modal centered title={t("action.register")} open={open} onCancel={() => { if (!submitting) { reset(); onClose(); } }} onOk={() => submit()} confirmLoading={submitting || previewing} okText={okText} cancelText={t("action.cancel")} destroyOnHidden width={previewSources.has(source ?? "") ? 720 : 520}>
    <Form form={form} layout="vertical" initialValues={{ revision: manualSeed?.revision || "", name: fromCatalog ? manualSeed?.id : undefined, source: localDirectory ? "local" : manualSeed?.source, source_id: manualSeed?.id, node_uuid: localDirectory?.node, path: localDirectory?.path }} onValuesChange={(changed) => {
      setRefusal(null);
      setTaken(null);
      if ("node_uuid" in changed || "path" in changed) { previewRequest.current++; setForce(false); setProblem(null); setPreview(null); }
      if ("source_id" in changed) setIDHintOpen(false);
      if ("source_url" in changed) setURLPreview(null);
      if ("source" in changed) {
        previewRequest.current++; setForce(false); setProblem(null);
        form.setFieldsValue({ source_id: "", name: "", revision: "", source_url: "", node_uuid: undefined, path: "" });
        setPreview(null);
        setURLPreview(null);
      }
    }}>
      <Form.Item label={t("column.source")} name="source" rules={[{ required: true, message: t("register.sourceRequired") }]}>
        <Select disabled={!!localDirectory || fromCatalog || previewing || submitting} placeholder={t("register.chooseSource")} options={[
          { value: "huggingface", label: "Hugging Face" },
          { value: "modelscope", label: "ModelScope" },
          { value: "url", label: t("source.url") },
          { value: "local", label: t("register.localPath"), disabled: !canReadNodes && !localDirectory },
        ]} />
      </Form.Item>
      {source === "local" ? <>
        {localStorages.choose && <Form.Item label={t("register.storage")}><Select aria-label={t("register.storage")} value={effectiveStorageId} disabled={previewing || submitting} onChange={(id) => { setStorageId(id); setPreview(null); }} options={localStorages.options.map((s) => ({ value: s.id, label: s.name }))} /></Form.Item>}
        <Form.Item label={t("detail.node")} name="node_uuid" rules={[{ required: true, whitespace: true, message: t("register.nodeRequired") }]}><NodePicker disabled={!!localDirectory} placeholder={t("register.selectOnlineNode")} aria-label={t("detail.node")} filter={{ state: ["online"] }} notFoundContent={t("download.noOnlineNodes")} /></Form.Item>
        <Form.Item label={t("register.modelDirectory")} name="path" rules={[{ required: true, whitespace: true, message: t("register.modelDirectoryRequired") }]} extra={t("register.modelDirectoryHelp")}><Input readOnly={!!localDirectory} placeholder="/models/Qwen/Qwen3-8B" /></Form.Item>
      </> : source === "url" ? <>
        <Form.Item label={t("register.directoryURL")} name="source_url" rules={[{ required: true, whitespace: true, message: t("register.directoryURLRequired") }]} extra={t("register.directoryURLHelp")}>
          <Input placeholder="https://hf-mirror.example.com/Qwen/Qwen3-0.6B" onPressEnter={(event) => { event.preventDefault(); void previewURL(); }} />
        </Form.Item>
        {/* Keep the host guidance without loading the policy or offering authorization. */}
        <OutboundHostAccess access={canConfigure ? outbound : { ...outbound, enabled: open, admin: false }} />
        <div className="mb-6">
          <Button loading={previewing} onClick={() => { void previewURL(); }}>{t("register.parseDirectory")}</Button>
        </div>
      </> : <>
        <Form.Item label={t("column.sourceID")} name="source_id" rules={[{ required: true, whitespace: true }]}><Input readOnly={fromCatalog} placeholder="Qwen/Qwen3-8B" /></Form.Item>
        <Collapse size="small" ghost items={[{ key: "advanced", label: t("register.advanced"), children: <Form.Item label={t("detail.revision")} name="revision" extra={t("register.revisionNote")}><Input readOnly={fromCatalog} placeholder={t("register.revisionPlaceholder")} /></Form.Item> }]} />
      </>}
      {source === "local" && problem && <Notice className="mb-4" tone={problem.rejected ? "warning" : "danger"} title={t(problem.rejected ? "register.inspectionWarning" : "register.failedTitle")}><div style={{ whiteSpace: "pre-wrap" }}>{problem.text}</div></Notice>}
      {source === "local" && problem?.forceable && <div className="mb-4 flex items-center gap-1"><label className="flex items-center gap-2"><Checkbox checked={force} onCheckedChange={setForce} />{t("register.forceDirectory")}</label><HelpTip content={t("register.forceHelp")} /></div>}
      {source === "local" && preview && <Alert type="success" showIcon message={t("register.localParsed")} description={<Descriptions size="small" column={2}><Descriptions.Item label={t("register.path")} span={2}>{preview.path}</Descriptions.Item><Descriptions.Item label={t("detail.architecture")}>{preview.arch || t("unrecognized")}</Descriptions.Item><Descriptions.Item label={t("detail.precision")}>{preview.precision || t("unrecognized")}</Descriptions.Item><Descriptions.Item label={t("register.context")}>{preview.context_length?.toLocaleString() || t("unrecognized")}</Descriptions.Item><Descriptions.Item label={t("register.directorySize")}>{formatBytes(preview.weight_bytes)}</Descriptions.Item><Descriptions.Item label={t("column.inputModalities")} span={2}><Modalities values={preview.input_modalities} /></Descriptions.Item></Descriptions>} style={{ marginBottom: 16 }} />}
      {source === "url" && urlPreview && <Alert type="success" showIcon message={t("register.urlParsed")} description={<Descriptions size="small" column={2}><Descriptions.Item label={t("register.directoryURLLabel")} span={2}>{urlPreview.source_url}</Descriptions.Item><Descriptions.Item label={t("detail.architecture")}>{urlPreview.arch || t("unrecognized")}</Descriptions.Item><Descriptions.Item label={t("detail.precision")}>{urlPreview.precision || t("unrecognized")}</Descriptions.Item><Descriptions.Item label={t("register.context")}>{urlPreview.context_length?.toLocaleString() || t("unrecognized")}</Descriptions.Item><Descriptions.Item label={t("register.directorySize")}>{formatBytes(urlPreview.weight_bytes)}</Descriptions.Item><Descriptions.Item label={t("register.fileCount")} span={2}>{urlPreview.files_count}</Descriptions.Item><Descriptions.Item label={t("column.inputModalities")} span={2}><Modalities values={urlPreview.input_modalities} /></Descriptions.Item></Descriptions>} style={{ marginBottom: 16 }} />}
      {previewSources.has(source ?? "") && parsed && <>
        <Form.Item label={t("register.modelID")} name="source_id" rules={[{ required: true, whitespace: true }]}><Input onPressEnter={(event) => { event.preventDefault(); void submit(); }} /></Form.Item>
        {idHint && <Notice className="mb-4" tone="info" title={productMessageText((key, options) => i18n.t(key, { ns: "common", ...options }), idHint)}
          action={suggestedID && <ForceButton variant="secondary" size="sm" onClick={() => { form.setFieldsValue({ source_id: suggestedID }); setIDHintOpen(false); }}>{t("register.useSuggestedID", { id: suggestedID })}</ForceButton>} />}
        {source === "local" && preview?.readme && <Card size="small" title={t("register.readmePreview", { truncated: preview.readme_truncated ? t("register.truncatedSuffix") : "" })} style={{ maxHeight: 220, overflow: "auto", marginBottom: 16 }}><MarkdownContent content={preview.readme} allowHtml /></Card>}
      </>}
      <Form.Item label={t("column.name")} name="name"><Input placeholder={t("register.displayNamePlaceholder")} /></Form.Item>
      {refusal && <Notice tone="danger" title={apiErrorText((key, options) => i18n.t(key, { ns: "common", ...options }), refusal)}
        action={<ForceButton variant="secondary" size="sm" disabled={submitting} onClick={() => void submit(true)}>{t("register.force")}</ForceButton>} />}
      {taken && <Notice tone="warning" title={apiErrorText((key, options) => i18n.t(key, { ns: "common", ...options }), taken)}
        action={<Link to={`/models?detail=${taken.params?.id}`} onClick={() => { reset(); onClose(); }}>{t("register.openExisting")}</Link>} />}
      {registrationError && <Notice tone="danger" title={t("catalog.registerFailed")}>{registrationError} {t("catalog.savedName")}</Notice>}
      {submitting && !fromCatalog && !manualSeed?.offline && (source === "huggingface" || source === "modelscope") && (
        <Alert type="info" showIcon message={t("register.fetchingMetadata", { source: source === "huggingface" ? "Hugging Face" : "ModelScope" })} />
      )}
    </Form>
  </Modal>;
}
