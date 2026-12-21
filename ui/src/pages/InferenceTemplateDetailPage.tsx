import { DetailList } from "../components/ui/detail-list";
import { CommunityCopies } from "./inferenceTemplates/CommunityCopies";
import { catalogView } from "./inferenceTemplates/communityLinks";
import { Fact } from "./inferenceTemplates/SpecFacts";
import TemplateSpecDetails from "./inferenceTemplates/TemplateSpecDetails";
import TemplateExportButton from "./inferenceTemplates/TemplateExportButton";
import { Component, Suspense, lazy, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import SaveIcon from "@hugeicons/core-free-icons/FloppyDiskIcon";
import { createHugeIcon } from "../lib/huge-icon";
import { useIcon } from "../lib/icon-context";
import CopyButton from "../components/CopyButton";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { Textarea } from "../components/ui/textarea";
import { Notice } from "../ui-kit/Notice";
import { Segmented } from "../ui-kit/Segmented";
import { SideDrawer } from "../ui-kit/SideDrawer";
import { Link, useNavigate, useParams, useSearchParams } from "react-router-dom";
import { useTranslation } from "react-i18next";

import { api, type EvaluateResponse, type InferenceSpec, type InferenceTemplate, type InferenceTemplateDetail, type InferenceTemplateIssue } from "../api";
import { APIError, apiErrorText } from "../apiError";
import { Badge } from "../components/ui/badge";
import { Tooltip } from "../components/ui/tooltip";
import { ConfirmPopover } from "../ui-kit/ConfirmPopover";
import { Button } from "../components/ui/button";
import { DropdownContent, DropdownMenu, DropdownTrigger } from "../components/ui/dropdown";
import { MenuItem } from "../components/ui/menu-item";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import { Result } from "../ui-kit/Result";
import { confirm, message } from "../ui-kit/feedback";
import EmptyState from "../components/EmptyState";
import TemplateWarnings from "../components/TemplateWarnings";
import PageHeader from "../components/PageHeader";
import VendorLogo from "../components/VendorLogo";
import { useVendorDictionary } from "../hooks/useVendorDictionary";
import { compareVendors } from "../vendors";
import { vendorName } from "../vendorName";
import { compactModelMetadata, editErrorOf, specChoiceLabel, specDisplayName, yamlModelID } from "./inferenceTemplateFlat.ts";
import { engineOptionLabel } from "../engineLabels";
import { inputModalityLabelKey, inputModalitiesOf, operationLabelKey, operationTypesOf } from "../modelInference";

// CodeMirror needs requestAnimationFrame; environments without it (test
// runners, restricted embedders) keep the plain textarea implementation.
const codeMirrorSupported = typeof window !== "undefined" && typeof window.requestAnimationFrame === "function";
const LazyYamlEditor = lazy(() => import("./yamlEditor"));

let editorSchemaPromise: Promise<unknown> | undefined;
function loadInferenceTemplateSchema(): Promise<unknown> {
  editorSchemaPromise ??= api.inferenceTemplateSchema().catch(() => undefined);
  return editorSchemaPromise;
}

class EditorBoundary extends Component<{ children: ReactNode; fallback: ReactNode }, { failed: boolean }> {
  state = { failed: false };
  static getDerivedStateFromError() { return { failed: true }; }
  render() { return this.state.failed ? this.props.fallback : this.props.children; }
}

const Save = createHugeIcon(SaveIcon);
const GIB = 1024 ** 3;

interface EditError { message: string; line?: number }

export default function InferenceTemplateDetailPage() {
  const { t, i18n } = useTranslation("inferenceTemplates");
  const { t: tCommon } = useTranslation("common");
  const Back = useIcon("arrow-left");
  const Loading = useIcon("loader");
  const navigate = useNavigate();
  const params = useParams();
  const [search, setSearch] = useSearchParams();
  // The list this detail was opened from, with its filters (?from=): the
  // breadcrumb, the back button and leaving after a delete all return to it.
  const fromList = search.get("from");
  const listURL = `/inference-templates${fromList ? `?${fromList}` : ""}`;
  const modelID = params["*"] || "";
  const [model, setModel] = useState<InferenceTemplateDetail>();
  // The route model_id `model` was fetched for. Clone navigates in place, so
  // right after it `model` is still the source template; its YAML must not be
  // loaded into the copy's editor.
  const [modelFor, setModelFor] = useState("");
  const [hasCopies, setHasCopies] = useState(false);
  const [loading, setLoading] = useState(true);
  const [error, setError] = useState("");
  const [engine, setEngine] = useState("");
  const [drawerSpec, setDrawerSpec] = useState<InferenceSpec>();
  const [preview, setPreview] = useState<EvaluateResponse>();
  const [previewLoading, setPreviewLoading] = useState(false);
  const previewRequest = useRef(0);
  const [editRequested, setEditing] = useState(search.get("edit") === "1");
  const canEdit = model?.specs.some(spec => spec.source === "user") ?? false;
  const editing = editRequested && modelFor === modelID && (canEdit || (!hasCopies && model?.source === "user"));
  const [yaml, setYAML] = useState("");
  const [savedYAML, setSavedYAML] = useState("");
  const [editError, setEditError] = useState<EditError>();
  // The editor's text comes from the server (api.inferenceTemplateYAML), which
  // writes it from the types the import reads, so saving it unchanged is
  // lossless. It is fetched when the editor opens and again after every reload.
  const [yamlState, setYAMLState] = useState<"idle" | "loading" | "ready" | "failed">("idle");
  const [yamlFailure, setYAMLFailure] = useState("");
  const yamlRequest = useRef(0);
  const [saving, setSaving] = useState(false);
  const [saveWarnings, setSaveWarnings] = useState<InferenceTemplateIssue[]>([]);
  const [errorFocus, setErrorFocus] = useState<{ line: number; nonce: number }>();
  const [editorSchema, setEditorSchema] = useState<unknown>();

  const load = async () => {
    const requested = modelID;
    setLoading(true); setError("");
    try {
      const detail = await api.inferenceTemplate(requested);
      const value = catalogView(detail);
      setHasCopies(value.specs.length !== detail.specs.length);
      setModel(value); setModelFor(requested);
      yamlRequest.current += 1;
      setYAML(""); setSavedYAML(""); setYAMLState("idle"); setEditError(undefined);
      const values = [...new Set(value.specs.map((spec) => spec.engine))];
      setEngine((current) => values.includes(current) ? current : (values.includes(value.detected_support?.preferred_engine || "") ? value.detected_support!.preferred_engine : values[0] || ""));
    } catch (reason) {
      // The server has no template under this model_id: nothing to retry.
      if (reason instanceof APIError && reason.status === 404) setModel(undefined);
      else setError((reason as Error).message);
    }
    finally { setLoading(false); }
  };
  useEffect(() => { void load(); }, [modelID]);
  const loadYAML = async (value: InferenceTemplate) => {
    const request = ++yamlRequest.current;
    setYAMLState("loading"); setYAMLFailure("");
    try {
      // A shared parent is edited through its user specs only.
      const text = await api.inferenceTemplateYAML(value.model_id, hasCopies || value.source === "upstream" ? "user" : undefined);
      if (request !== yamlRequest.current) return;
      setYAML(text); setSavedYAML(text); setYAMLState("ready");
    } catch (reason) {
      if (request !== yamlRequest.current) return;
      setYAMLFailure((reason as Error).message); setYAMLState("failed");
    }
  };
  useEffect(() => {
    if (editing && model && modelFor === modelID && yamlState === "idle") void loadYAML(model);
  }, [editing, model, modelFor, modelID, yamlState]);
  // React Router keeps this component mounted across model_id changes (clone
  // navigates in place), so the edit=1 initial state only fires on a real
  // mount. Re-sync from the URL whenever the model identity changes.
  useEffect(() => { setEditing(search.get("edit") === "1"); }, [modelID]);
  useEffect(() => {
    if (!editing || !codeMirrorSupported) return;
    void loadInferenceTemplateSchema().then((schema) => { if (schema) setEditorSchema(schema); });
  }, [editing]);

  const engines = useMemo(() => [...new Set(model?.specs.map((spec) => spec.engine) || [])].sort((left, right) =>
    Number(right === "vllm") - Number(left === "vllm") || left.localeCompare(right)), [model]);
  const specs = useMemo(() => model?.specs.filter((spec) => !engine || spec.engine === engine) || [], [model, engine]);
  const vendorOrder = useVendorDictionary();
  const specGroups = useMemo(() => {
    const groups = new Map<string, InferenceSpec[]>();
    for (const spec of specs) {
      const vendor = spec.gpus.vendor.trim().toLowerCase();
      groups.set(vendor, [...(groups.get(vendor) || []), spec]);
    }
    return [...groups.entries()].sort(([left], [right]) => compareVendors(left, right, vendorOrder.map((entry) => entry.id)));
  }, [specs, vendorOrder]);

  const openSpec = async (spec: InferenceSpec) => {
    const request = ++previewRequest.current;
    setDrawerSpec(spec); setPreview(undefined); setPreviewLoading(true);
    try {
      if (!model) return;
      // The server applies the template predicate, unsupported rules and
      // placement constraints before choosing a preview node.
      const value = await api.evaluate({ template_id: model.id, template_spec_source: spec.source, template_spec_name: spec.name, placement_mode: "auto", engine: spec.engine, quick_params: {}, placement: {} });
      if (request === previewRequest.current) setPreview(value);
    } catch (reason) { if (request === previewRequest.current) message.error((reason as Error).message); }
    finally { if (request === previewRequest.current) setPreviewLoading(false); }
  };

  const clone = async (spec?: InferenceSpec) => {
    if (!model) return;
    try {
      const copy = await api.cloneInferenceTemplate(model.model_id, undefined, undefined, spec);
      const next = new URLSearchParams({ edit: "1" });
      if (search.get("from")) next.set("from", search.get("from")!);
      navigate(`/inference-templates/${copy.model_id}?${next}`);
    }
    catch (reason) { message.error(t("detail.cloneFailed", { detail: (reason as Error).message })); }
  };
  const syncEditParam = () => {
    const next = new URLSearchParams(search); next.delete("edit"); setSearch(next);
  };
  const closeEditor = () => {
    if (yaml === savedYAML) { setEditing(false); setEditError(undefined); syncEditParam(); return; }
    confirm({
      title: t("editor.discardTitle"),
      content: t("editor.discardBody"),
      okText: t("editor.discard"),
      okButtonProps: { danger: true },
      cancelText: t("editor.keepEditing"),
      onOk: () => { setEditing(false); setEditError(undefined); syncEditParam(); },
    });
  };
  const focusErrorLine = (line: number) => {
    setErrorFocus({ line, nonce: Date.now() });
  };
  const save = () => {
    // The import path saves with overwrite semantics: renaming model_id onto
    // an existing user template silently replaces its same-named specs, so a
    // rename always needs an explicit confirmation first.
    const target = yamlModelID(yaml);
    if (model && target && target !== model.model_id) {
      confirm({
        title: t("editor.modelChangedTitle"),
        content: t("editor.modelChangedBody", { from: model.model_id, to: target }),
        okText: t("editor.overwriteSave"),
        okButtonProps: { danger: true },
        cancelText: t("editor.keepEditing"),
        onOk: () => { void doSave(); },
      });
      return;
    }
    void doSave();
  };
  const doSave = async () => {
    setSaving(true);
    try {
      const target = yamlModelID(yaml);
      const result = await api.importInferenceTemplates(new File([yaml], "custom.yaml", { type: "application/yaml" }), true);
      setSaveWarnings(result?.warnings ?? []);
      message.success(t("flat.saved")); setEditing(false); setEditError(undefined);
      if (model && target && target !== model.model_id) {
        // the saved template lives under the new identity now
        navigate(`/inference-templates/${target.split("/").map(encodeURIComponent).join("/")}`);
        return;
      }
      syncEditParam();
      await load();
    } catch (reason) {
      setEditError(editErrorOf((reason as Error).message));
    } finally { setSaving(false); }
  };
  const resetEditor = () => { setYAML(savedYAML); setEditError(undefined); };
  const confirmTemplateDeletion = (target: InferenceTemplate) => confirm({
    title: t("editor.deleteTemplate"),
    content: <p className="m-0 text-fg-muted">{t("editor.deleteTemplateBody", { name: target.model_id })}</p>,
    okText: t("editor.deleteTemplate"),
    cancelText: t("flat.cancel"),
    okButtonProps: { danger: true },
    onOk: async () => {
      try {
        await api.deleteInferenceTemplate(target.model_id);
      } catch (reason) {
        throw new Error(apiErrorText(tCommon, reason));
      }
      message.success(t("editor.templateDeleted", { name: target.model_id }));
      navigate(listURL);
    },
  });
  const deleteSpec = async (spec: InferenceSpec) => {
    if (!model) return;
    try {
      const result = await api.deleteInferenceTemplateSpec(model.model_id, spec.name);
      message.success(t(result.model_deleted ? "editor.modelDeleted" : "editor.specDeleted", { name: result.model_deleted ? model.model_id : spec.name }));
      if (result.model_deleted) {
        navigate(listURL);
        return;
      }
      await load();
    } catch (reason) { message.error((reason as Error).message); }
  };

  if (loading) return <div className="template-detail-loading" role="status" aria-label={t("page.loading")}><Loading size={32} className="motion-safe:animate-spin text-fg-brand" /></div>;
  if (error) return <Notice tone="danger" role="alert" title={t("detail.loadFailed", { detail: error })} action={<Button variant="secondary" onClick={() => void load()}>{t("flat.retry")}</Button>} />;
  if (!model) return <Result title={t("detail.notFound")} actions={<Button variant="secondary" onClick={() => navigate(listURL)}>{t("detail.back")}</Button>} />;

  const operations = operationTypesOf(model.specs.flatMap((spec) => spec.api?.operations ?? []));
  const modalities = inputModalitiesOf(model.input_modalities);
  return <div className="resource-page inference-template-detail-page">
    <PageHeader title={model.display_title || model.model_id} description={compactModelMetadata(model)} parents={[<Link key="list" to={listURL} state={{ focusModel: modelID }}>{t("breadcrumb.templates")}</Link>]} extra={<div className="flex flex-wrap items-center gap-2">
      <Button variant="secondary" leadingIcon={Back} onClick={() => navigate(listURL, { state: { focusModel: modelID } })}>{t("detail.back")}</Button>
      {model.can_export && <TemplateExportButton model={model} />}
      {model.specs.length > 0 && (model.export_single_only ? <DropdownMenu>
        <DropdownTrigger render={<Button variant="secondary" leadingIcon={ConsoleIcon.copy} trailingIcon={ConsoleIcon.chevronDown}>{t("detail.clone")}</Button>} />
        <DropdownContent align="end">
          {model.specs.map((item, index) => <MenuItem key={item.id} index={index}
            label={specChoiceLabel(item, t)}
            onSelect={() => void clone(item)} />)}
        </DropdownContent>
      </DropdownMenu> : <Button variant="secondary" leadingIcon={ConsoleIcon.copy} onClick={() => void clone()}>{t("detail.clone")}</Button>)}
      {canEdit && <Button variant="secondary" leadingIcon={ConsoleIcon.edit} onClick={() => setEditing(true)}>{t("flat.edit")}</Button>}
      {model.can_delete && (
        <Button variant="tertiary" className="text-fg-danger" leadingIcon={ConsoleIcon.delete} onClick={() => confirmTemplateDeletion(model)}>
          {t("editor.deleteTemplate")}
        </Button>
      )}
    </div>} />
    <TemplateWarnings warnings={saveWarnings} onClose={() => setSaveWarnings([])} />
    <DetailList className="template-model-facts grid gap-0 p-0 sm:[--fact-columns:2] xl:[--fact-columns:3]">
      <Fact label={t("detail.modelID")}><span>{model.model_id}<CopyButton size="xs" className="-my-1 ml-1 align-middle text-fg-brand" text={model.model_id} label={t("runtime.copy", { field: t("detail.modelID") })} /></span></Fact>
      <Fact label={t("detail.source")}><Badge size="sm" color={model.source === "user" ? "purple" : "blue"}>{t(model.source === "community" ? "market.readOnly" : model.source === "user" ? "flat.userSource" : "flat.builtInSource")}</Badge></Fact>
      <Fact label={t("flat.context")}>{model.context_length ? model.context_length.toLocaleString(i18n.language) : "—"}</Fact>
      {model.specs.length > 0 && <Fact label={t("flat.specCount")}>{model.specs.length}</Fact>}
      <Fact label={t("detail.operations")} className="sm:col-span-full xl:col-span-4">
        {operations.length ? operations.map(value => <Badge key={value} size="sm" color="blue">{t(operationLabelKey[value])}</Badge>) : "—"}
      </Fact>
      {model.parameter_count && <Fact label={t("facts.parameters")}>{model.parameter_count}</Fact>}
      {model.architecture && <Fact label={t("facts.architecture")}>{model.architecture}</Fact>}
      {model.release_date && <Fact label={t("facts.released")}>{model.release_date}</Fact>}
      <Fact label={t("detail.inputModalities")} className="col-span-full">
        {modalities.length ? modalities.map(value => <Badge key={value} size="sm">{t(inputModalityLabelKey[value])}</Badge>) : "—"}
      </Fact>
    </DetailList>
    {hasCopies && <CommunityCopies key={model.model_id} modelKey={model.model_id} />}
    {engines.length >= 2 && <div className="template-engine-switch w-fit max-w-full"><Segmented label={t("detail.engine")} value={engine} options={engines.map((value) => ({ value, label: engineOptionLabel(value) }))} onChange={setEngine} /></div>}
    {model.detected_support?.warnings.map((item, index) => <Notice key={`${item.reason}:${index}`} tone="warning" title={item.reason}>{item.alternative_available && t("flat.alternativeAvailable")}</Notice>)}
    <div className="template-spec-groups">{specGroups.map(([vendor, vendorSpecs]) => <section className="template-spec-vendor-group" key={vendor}>
      <header>
        <VendorLogo vendor={vendor} size={22} />
        <strong className="font-semibold text-fg-default">{t("detail.vendorGroup", { vendor: vendorName(vendor, t), count: vendorSpecs.length })}</strong>
      </header>
      <div className="template-spec-list">{vendorSpecs.map((spec) => <article className="template-detail-table-row" key={`${spec.source}:${spec.name}`}>
        <div>
          <strong className="font-semibold text-fg-default">{specDisplayName(spec, i18n.language)}</strong>
          <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
            <Badge size="sm" color={spec.source === "user" ? "purple" : "blue"}>{t(spec.source === "user" ? "flat.userSource" : "flat.builtInSource")}</Badge>
            <Badge size="sm">{spec.scenario || t("scenario.general")}</Badge>
            <Badge size="sm" color="indigo">{spec.quantization}</Badge>
            <span className="text-fg-muted">{spec.weight_bytes ? `${(spec.weight_bytes / GIB).toFixed(1)} GiB` : t("detail.sizePending")}</span>
          </div>
        </div>
        <Badge size="sm" className="h-auto! min-h-badge-sm max-w-full justify-self-start whitespace-normal [overflow-wrap:anywhere]"><code>{spec.name}</code></Badge>
        <Tooltip content={spec.image} className="max-w-sm [overflow-wrap:anywhere]"><span className="min-w-0 truncate text-fg-default">{spec.image}</span></Tooltip>
        <div className="flex items-center gap-2">
          <Button variant="secondary" onClick={() => void openSpec(spec)}>{t("flat.details")}</Button>
          <Button variant="primary" leadingIcon={ConsoleIcon.deployments}
            onClick={() => navigate(`/deploy?template=${model.id}&spec_source=${encodeURIComponent(spec.source)}&spec=${encodeURIComponent(spec.name)}`)}>{t("detail.deploy")}</Button>
          {spec.source === "user" && <ConfirmPopover destructive
            trigger={<Button variant="tertiary" iconOnly className="text-fg-danger [&_[data-slot=button-background]]:border-danger-border"
              aria-label={t("editor.deleteSpec", { name: spec.name })} title={t("editor.deleteSpec", { name: spec.name })}><ConsoleIcon.delete aria-hidden /></Button>}
            title={t("editor.deleteSpecTitle")} confirmText={t("editor.deleteSpecOk")} cancelText={t("flat.cancel")} onConfirm={() => deleteSpec(spec)}>
            {t("editor.deleteSpecBody", { name: spec.name })}
          </ConfirmPopover>}
        </div>
      </article>)}</div>
    </section>)}{!hasCopies && !specs.length && <EmptyState compact description={t("flat.emptySpecs")} />}</div>
    <SideDrawer open={Boolean(drawerSpec)} width={760} title={drawerSpec && specDisplayName(drawerSpec, i18n.language)}
      extra={model.can_export && drawerSpec && <TemplateExportButton model={model} spec={drawerSpec} />} onClose={() => { previewRequest.current += 1; setDrawerSpec(undefined); }}>
      {drawerSpec && <TemplateSpecDetails model={model} spec={drawerSpec} preview={preview} loading={previewLoading} />}
    </SideDrawer>
    <Dialog open={editing} onOpenChange={(open, details) => {
      if (open) return;
      if (saving) { details.cancel(); return; }
      closeEditor();
    }}>
      <DialogContent className="flex h-[min(82dvh,860px)] max-w-[960px] flex-col overflow-y-auto" closeButtonLabel={tCommon("actions.close")} closeButtonDisabled={saving}>
        <DialogHeader className="shrink-0 pr-8">
          <DialogTitle>{t("flat.editYAML")}</DialogTitle>
        </DialogHeader>
        {yamlState === "loading" && <div className="template-detail-loading" role="status" aria-label={t("page.loading")}><Loading size={16} className="motion-safe:animate-spin text-fg-brand" /></div>}
        {yamlState === "failed" && <Notice tone="danger" role="alert" title={t("editor.loadFailed", { detail: yamlFailure })} action={<Button variant="secondary" onClick={() => setYAMLState("idle")}>{t("flat.retry")}</Button>} />}
        {yamlState === "ready" && <EditorBoundary fallback={<EditorTextArea ariaLabel={t("flat.editYAML")} value={yaml} onChange={setYAML} errorFocus={errorFocus} />}>
          <Suspense fallback={<EditorTextArea ariaLabel={t("flat.editYAML")} value={yaml} onChange={setYAML} />}>
            {codeMirrorSupported
              ? <LazyYamlEditor value={yaml} onChange={setYAML} schema={editorSchema} ariaLabel={t("flat.editYAML")} errorFocus={errorFocus} />
              : <EditorTextArea ariaLabel={t("flat.editYAML")} value={yaml} onChange={setYAML} errorFocus={errorFocus} />}
          </Suspense>
        </EditorBoundary>}
        {editError && <Notice className="mt-3 shrink-0" tone="danger" role="alert" title={t("editor.saveFailed")}>
          <div className="flex items-baseline gap-2">
            {editError.line && <Button variant="link" onClick={() => focusErrorLine(editError.line!)}>{t("editor.line", { line: editError.line })}</Button>}
            <span className="break-words">{editError.message}</span>
          </div>
        </Notice>}
        <DialogFooter className="mt-4 shrink-0 flex-wrap">
          <Button variant="secondary" leadingIcon={ConsoleIcon.refresh} disabled={saving || yamlState !== "ready" || yaml === savedYAML} onClick={resetEditor}>{t("editor.reset")}</Button>
          <Button variant="primary" leadingIcon={Save} loading={saving} disabled={yamlState !== "ready"} onClick={save}>{t("flat.save")}</Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  </div>;
}

// Plain-textarea editor: the always-available implementation, also serving as
// the Suspense placeholder and the ErrorBoundary fallback for the CodeMirror
// path. Behavior parity matters - Tab indenting and error-line focus are part
// of the quick-win editor contract.
function EditorTextArea({ ariaLabel, value, onChange, errorFocus }: { ariaLabel: string; value: string; onChange: (value: string) => void; errorFocus?: { line: number; nonce: number } }) {
  const editorRef = useRef<HTMLTextAreaElement>(null);
  useEffect(() => {
    if (!errorFocus) return;
    const element = editorRef.current;
    if (!element) return;
    const lines = element.value.split("\n");
    let start = 0;
    for (let index = 0; index < Math.min(errorFocus.line - 1, lines.length); index++) start += lines[index].length + 1;
    const target = lines[errorFocus.line - 1] ?? "";
    element.focus();
    element.setSelectionRange(start, Math.min(start + target.length, element.value.length));
    const lineHeight = Number.parseFloat(getComputedStyle(element).lineHeight) || 20;
    element.scrollTop = Math.max(0, (errorFocus.line - 3) * lineHeight);
  }, [errorFocus]);
  return <Textarea
    ref={editorRef}
    className="template-yaml-editor"
    aria-label={ariaLabel}
    value={value}
    onChange={(event) => { onChange(event.target.value); }}
    onKeyDown={(event) => {
      if (event.key !== "Tab" || event.shiftKey || event.ctrlKey || event.metaKey || event.altKey) return;
      event.preventDefault();
      const element = event.currentTarget;
      const start = element.selectionStart;
      const end = element.selectionEnd;
      onChange(`${element.value.slice(0, start)}  ${element.value.slice(end)}`);
      const restoreCaret = () => element.setSelectionRange(start + 2, start + 2);
      if (typeof requestAnimationFrame === "function") requestAnimationFrame(restoreCaret);
      else restoreCaret();
    }}
    spellCheck={false}
  />;
}
