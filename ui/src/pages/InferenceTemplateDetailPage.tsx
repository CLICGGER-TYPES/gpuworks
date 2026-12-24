import { useSessionUser } from "../components/sessionUser";
import { LocalRecordBar } from "./inferenceTemplates/LocalRecordBar";
import { TemplateDetail, MoreActions, Preparation, Properties, useTemplateServices, type DetailSection } from "./inferenceTemplates/TemplateDetail";
import { CatalogRuntime, CatalogFiles } from "./inferenceTemplates/CatalogPanels";
import { ReleaseGuide } from "./inferenceTemplates/ReleasePreview";
import SpecUsage from "./inferenceTemplates/SpecUsage";
import { CommunityCopies } from "./inferenceTemplates/CommunityCopies";
import { catalogView } from "./inferenceTemplates/communityLinks";
import { SpecMonitoring } from "./inferenceTemplates/SpecFacts";
import TemplateExportButton from "./inferenceTemplates/TemplateExportButton";
import { Component, Suspense, lazy, useEffect, useMemo, useRef, useState, type ReactNode } from "react";
import SaveIcon from "@hugeicons/core-free-icons/FloppyDiskIcon";
import { createHugeIcon } from "../lib/huge-icon";
import { useIcon } from "../lib/icon-context";
import CopyButton from "../components/CopyButton";
import { Dialog, DialogContent, DialogFooter, DialogHeader, DialogTitle } from "../components/ui/dialog";
import { Textarea } from "../components/ui/textarea";
import { Notice } from "../ui-kit/Notice";
import { useLocation, useNavigate, useParams, useSearchParams } from "react-router-dom";
import { useTranslation } from "react-i18next";

import { api, type InferenceSpec, type InferenceTemplate, type InferenceTemplateDetail, type InferenceTemplateIssue } from "../api";
import { APIError, apiErrorText } from "../apiError";
import { Badge } from "../components/ui/badge";
import { Button } from "../components/ui/button";
import { DropdownContent, DropdownMenu, DropdownTrigger } from "../components/ui/dropdown";
import { MenuItem } from "../components/ui/menu-item";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import { Result } from "../ui-kit/Result";
import { confirm, message } from "../ui-kit/feedback";
import EmptyState from "../components/EmptyState";
import TemplateWarnings from "../components/TemplateWarnings";
import VendorLogo from "../components/VendorLogo";
import { useVendorDictionary } from "../hooks/useVendorDictionary";
import { compareVendors } from "../vendors";
import { predicateLabel, editErrorOf, specChoiceLabel, specDisplayName, yamlModelID } from "./inferenceTemplateFlat.ts";
import { engineDisplayName } from "../engineLabels";
import { inputModalityLabelKey, inputModalitiesOf, specMatchesTemplateModelType, templateModelTypeLabelKey, templateModelTypes } from "../modelInference";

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

function CatalogActions({ compact, children }: { compact: boolean; children: ReactNode }) {
  return compact ? <MoreActions>{children}</MoreActions> : <>{children}</>;
}

const Save = createHugeIcon(SaveIcon);
const GIB = 1024 ** 3;

interface EditError { message: string; line?: number }

export default function InferenceTemplateDetailPage() {
  const user = useSessionUser();
  const params = useParams();
  return <CatalogDetail key={[user?.tenant?.id, user?.id, user?.role, params["*"]].join("|")} />;
}

function CatalogDetail() {
  const { t, i18n } = useTranslation("inferenceTemplates");
  const { t: tCommon } = useTranslation("common");
  const { state } = useLocation();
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
  const source = new URLSearchParams(fromList ?? "").get("view");
  const mine = source === "mine" || (source !== "builtin" && model?.source === "user");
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
  useEffect(() => {
    if (!editing || !codeMirrorSupported) return;
    void loadInferenceTemplateSchema().then((schema) => { if (schema) setEditorSchema(schema); });
  }, [editing]);

  const vendorOrder = useVendorDictionary();
  const specs = useMemo(() => {
    const order = vendorOrder.map(entry => entry.id);
    const preferred = model?.detected_support?.preferred_engine || "vllm";
    const source = mine ? "user" : "upstream";
    return [...(model?.specs ?? [])].sort((a, b) =>
      Number(b.source === source) - Number(a.source === source) ||
      Number(b.engine === preferred) - Number(a.engine === preferred) ||
      a.engine.localeCompare(b.engine) || compareVendors(a.gpus.vendor, b.gpus.vendor, order));
  }, [model, vendorOrder, mine]);

  const requestedSpec = search.get("spec");
  const requestedSource = search.get("spec_source");
  const explicit = requestedSpec != null || requestedSource != null;
  const spec = explicit ? specs.find(item => item.source === requestedSource && item.name === requestedSpec) : specs[0];
  const editable = spec?.source === "user";
  const services = useTemplateServices(editable ? model?.id ?? 0 : 0, editable ? [spec] : []);

  const clone = async (spec?: InferenceSpec) => {
    if (!model) return;
    try {
      const copy = await api.cloneInferenceTemplate(model.model_id, undefined, undefined, spec);
      const next = new URLSearchParams({ edit: "1" });
      next.set("from", source === "mine" && fromList ? fromList : "view=mine");
      navigate(`/inference-templates/${copy.model_id}?${next}`);
    }
    catch (reason) { message.error(t("detail.cloneFailed", { detail: (reason as Error).message })); }
  };
  const syncEditParam = () => {
    const next = new URLSearchParams(search); next.delete("edit"); setSearch(next, { replace: true, state });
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
    content: <p className="m-0 text-fg-muted">{t(target.specs.length > 1 ? "editor.deleteTemplateAll" : "editor.deleteTemplateBody",
      { name: target.display_title || target.model_id, count: target.specs.length })}</p>,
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
  const confirmPlanDeletion = (target: InferenceTemplate, item: InferenceSpec) => confirm({
    title: t("editor.deleteSpec"),
    content: t("editor.deleteSpecBody", { name: specDisplayName(item, i18n.language) }),
    okText: t("editor.deleteSpec"),
    cancelText: t("flat.cancel"),
    okButtonProps: { danger: true },
    onOk: async () => {
      try {
        const result = await api.deleteInferenceTemplateSpec(target.model_id, item.name);
        message.success(t(result.model_deleted ? "editor.templateDeleted" : "editor.specDeleted",
          { name: result.model_deleted ? target.model_id : specDisplayName(item, i18n.language) }));
        if (result.model_deleted || !target.specs.some(other => other.source === "user" && other.name !== item.name)) {
          navigate(listURL);
          return;
        }
        const next = new URLSearchParams(search);
        next.delete("spec");
        next.delete("spec_source");
        setSearch(next, { replace: true, state });
        await load();
      } catch (reason) {
        throw new Error(apiErrorText(tCommon, reason));
      }
    },
  });

  if (loading) return <div className="template-detail-loading" role="status" aria-label={t("page.loading")}><Loading size={32} className="motion-safe:animate-spin text-fg-brand" /></div>;
  if (error) return <Notice tone="danger" role="alert" title={t("detail.loadFailed", { detail: error })} action={<Button variant="secondary" onClick={() => void load()}>{t("flat.retry")}</Button>} />;
  if (!model) return <Result title={t("detail.notFound")} actions={<Button variant="secondary" onClick={() => navigate(listURL)}>{t("detail.back")}</Button>} />;

  if (!spec && explicit) {
    return <Result title={t("related.missing")} actions={<Button variant="secondary" onClick={() => navigate(listURL)}>{t("detail.back")}</Button>} />;
  }
  const modelTypes = templateModelTypes.filter(type => specMatchesTemplateModelType(spec?.api, type));
  const modalities = inputModalitiesOf(model.input_modalities);
  const key = (item: InferenceSpec) => item.source + ":" + item.name;
  const readme = (i18n.language.startsWith("zh") ? model.readme_zh_cn_content : model.readme_en_content)
    || model.readme_en_content || model.readme_zh_cn_content;
  const sections: DetailSection[] = [];
  if (spec) {
    sections.push({ key: "runtime", title: t("detail.configuration"), body: <CatalogRuntime key={key(spec)} id={model.id} spec={spec} /> },
    { key: "files", title: t("record.files"), body: <CatalogFiles key={key(spec)} model={model} spec={spec} /> },
    { key: "api", title: t("record.api"), body: <div key={key(spec)} className="grid min-w-0 gap-4">
      <SpecUsage spec={spec} templateID={model.id} />
      <SpecMonitoring spec={spec} />
    </div> });
  }
  if (editable) sections.push(services);
  return <div className="template-record-page">
    <LocalRecordBar query={fromList ?? ""} model={modelID} source={mine ? "mine" : "builtin"} busy={editing || saving} />
    <TemplateWarnings warnings={saveWarnings} onClose={() => setSaveWarnings([])} />
    <TemplateDetail modelID={model.model_id} selection={{ model, spec }} title={model.display_title || model.model_id}
      description={<>{model.model_id}<CopyButton size="xs" className="-my-1 ml-1 align-middle text-fg-brand" text={model.model_id} label={t("runtime.copy", { field: t("detail.modelID") })} />
        {spec && specs.length > 1 && <span className="ml-2">{specDisplayName(spec, i18n.language)} · {engineDisplayName(spec.engine)}</span>}</>}
      status={spec && <Badge size="sm" color={editable ? "purple" : "blue"}>{t(editable ? "flow.editable" : "record.builtin")}</Badge>}
      actions={<>
        <CatalogActions compact={(mine || editable) && !!(model.can_export || model.can_delete || specs.length)}>
          {model.can_export && <TemplateExportButton model={model} />}
          {model.specs.length > 0 && (model.export_single_only ? <DropdownMenu>
            <DropdownTrigger render={<Button variant="secondary" leadingIcon={ConsoleIcon.copy} trailingIcon={ConsoleIcon.chevronDown}>{t("detail.clone")}</Button>} />
            <DropdownContent align="end">
              {model.specs.map((item, index) => <MenuItem key={item.id} index={index}
                label={specChoiceLabel(item, t)}
                onSelect={() => void clone(item)} />)}
            </DropdownContent>
          </DropdownMenu> : <Button variant="secondary" leadingIcon={ConsoleIcon.copy} onClick={() => void clone(spec)}>{t("detail.clone")}</Button>)}
          {editable && model.can_delete_spec && <Button variant="tertiary" className="text-fg-danger" leadingIcon={ConsoleIcon.delete}
            onClick={() => confirmPlanDeletion(model, spec)}>{t("editor.deleteSpec")}</Button>}
          {model.can_delete && (
            <Button variant="tertiary" className="text-fg-danger" leadingIcon={ConsoleIcon.delete} onClick={() => confirmTemplateDeletion(model)}>
              {t("editor.deleteTemplate")}
            </Button>
          )}
        </CatalogActions>
        {editable && <Button variant="secondary" leadingIcon={ConsoleIcon.edit} onClick={() => setEditing(true)}>{t("flat.edit")}</Button>}
        {spec && <Button variant="primary" leadingIcon={ConsoleIcon.deployments}
          onClick={() => navigate(`/deploy?template=${model.id}&spec_source=${encodeURIComponent(spec.source)}&spec=${encodeURIComponent(spec.name)}`)}>{t("detail.deploy")}</Button>}
      </>}
      properties={<Properties basic={[
        [t("detail.source"), t(editable ? "flat.userSource" : spec ? "flat.builtInSource" : "market.readOnly")],
        [t("detail.operations"), modelTypes.length ? modelTypes.map(value => t(templateModelTypeLabelKey[value])).join(" / ") : "—"],
        [t("detail.inputModalities"), modalities.length ? modalities.map(value => t(inputModalityLabelKey[value])).join(" / ") : "—"],
        [t("flat.context"), model.context_length?.toLocaleString(i18n.language) || "—"],
        [t("facts.parameters"), model.parameter_count || "—"],
        [t("facts.architecture"), model.architecture || "—"],
        [t("facts.released"), model.release_date || "—"],
      ]} resources={spec ? [
        [t("record.spec"), <><span>{specDisplayName(spec, i18n.language)}</span> · {spec.scenario || t("scenario.general")}</>],
        [t("flat.specID"), spec.name],
        [t("detail.engine"), engineDisplayName(spec.engine)],
        [t("market.fields.quantization"), spec.quantization?.toUpperCase() || "—"],
        [t("columns.vendor"), <VendorLogo vendor={spec.gpus.vendor} size={22} />],
        [t("flat.gpus"), predicateLabel(spec)],
        [t("record.size"), spec.weight_bytes ? `${(spec.weight_bytes / GIB).toFixed(1)} GiB` : t("detail.sizePending")],
      ] : []} deployment={spec && { image: spec.image, weights: spec.weight_sources }} />}
      overview={<>
        {model.detected_support?.warnings.map((item, index) => <Notice key={index} tone="warning" title={item.reason}>{item.alternative_available && t("flat.alternativeAvailable")}</Notice>)}
        {hasCopies && <CommunityCopies key={model.model_id} modelKey={model.model_id} />}
        {!hasCopies && !spec && <EmptyState compact description={t("flat.emptySpecs")} />}
        {readme ? <ReleaseGuide text={readme} /> : spec && <article className="grid gap-3 text-body">
          <h2 className="text-heading font-semibold">{t("record.guide")}</h2>
          <p>{t("record.info", { model: model.display_title || model.model_id, engine: engineDisplayName(spec.engine), spec: specDisplayName(spec, i18n.language) })}</p>
          <Preparation spec={spec} />
          <EmptyState compact description={t("detail.noInstructions")} />
        </article>}
      </>} sections={sections} />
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
