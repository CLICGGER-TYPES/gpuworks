import { useCallback, useEffect, useRef, useState } from "react";
import { useForm, useWatch, type UseFormReturn } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { api, type ImageArchivePreview, type ArchiveImageMetadata, type NodeImageSelection, type ImageCatalogEntry, type ImageEngineOption } from "../../api";
import { useConsoleActions } from "../../extensions/featureAccess";
import { Button } from "../../components/ui/button";
import { Input } from "../../components/ui/input";
import { Switch } from "../../components/ui/switch";
import { Combobox, ComboboxChip, ComboboxChips, ComboboxChipsInput } from "../../components/ui/combobox";
import { OutboundHostAccess, useOutboundHostAccess } from "../../components/OutboundHostAccess";
import { SideDrawer } from "../../ui-kit/SideDrawer";
import { FormField } from "../../ui-kit/form/FormField";
import { formSubmit } from "../../ui-kit/form/submit";
import { Notice } from "../../ui-kit/Notice";
import { HelpTip } from "../../ui-kit/HelpTip";
import { Spinner } from "../../ui-kit/Spinner";
import { OptionSelect } from "../../ui-kit/OptionSelect";
import ImageNodeArchiveFields, { type NodeArchive } from "./ImageNodeArchiveFields";
import RuntimeImagePicker from "./RuntimeImagePicker";
import ImageArchiveURLImport from "./ImageArchiveURLImport";
import ImageCommunityBrowser from "./ImageCommunityBrowser";
import { isArchiveURL } from "./ImagePageHelpers";

export type ImageImportFields = {
  series_name: string; image_ref: string; engine: string; engine_version: string;
  framework: string; framework_version: string; arch: string; rolling_tag: boolean; registry_sources: string[];
};
export const imageImportDefaults: ImageImportFields = {
  series_name: "", image_ref: "", engine: "", engine_version: "", framework: "",
  framework_version: "", arch: "multi", rolling_tag: false, registry_sources: [],
};
const archiveFields = ["image_ref", "engine", "engine_version", "framework", "framework_version", "arch"] as const;
const frameworks = [
  { value: "cuda", label: "CUDA" }, { value: "cann", label: "CANN" },
  { value: "rocm", label: "ROCm" }, { value: "hggc", label: "HGGC" },
  { value: "dtk", label: "DTK" }, { value: "metal", label: "Metal" }, { value: "xre", label: "XRE" },
];

type Props = {
  open: boolean;
  onClose: () => void;
  form: UseFormReturn<ImageImportFields>;
  importing: boolean;
  importCustom: (value: ImageImportFields, source?: NodeArchive | NodeImageSelection) => Promise<void> | void;
  hasExplicitTag: (ref: string) => boolean;
  sourceTab: "community" | "custom";
  /** Catalog versions searched for a reference matching a pasted archive. */
  versions: ImageCatalogEntry[];
  /** Opens the matched version and records the archive URL on it. */
  onArchiveURLMatched: (version: ImageCatalogEntry, preview: ImageArchivePreview) => void;
};

/**
 * ImageImportDrawer adds one community or custom image. Any reference is
 * accepted and any engine of the server's image engine dictionary can be
 * declared, callable included; the system catalog is never edited here.
 */
export default function ImageImportDrawer({
  open,
  onClose,
  form,
  importing,
  importCustom,
  hasExplicitTag,
  sourceTab,
  versions,
  onArchiveURLMatched,
}: Props) {
  const { t } = useTranslation("images");
  // The engines an image may declare, their labels and their order are the
  // server's dictionary (GET /images/engines); the form adds nothing to it.
  const [engines, setEngines] = useState<ImageEngineOption[] | null>(null);
  const [enginesError, setEnginesError] = useState<string | null>(null);
  const [savePhase, setSavePhase] = useState<"idle" | "validating" | "authorizing">("idle");
  const authorizing = savePhase === "authorizing";
  const formElement = useRef<HTMLFormElement>(null);
  const [sourceDraft, setSourceDraft] = useState("");
  const [previewing, setPreviewing] = useState(false);
  const [importMethod, setImportMethod] = useState("local");
  const { actions } = useConsoleActions();
  const drawerOpen = open && actions.has("images.manage");
  const canReadNodes = actions.has("nodes.read");
  const methods = [
    ...(canReadNodes && actions.has("images.distribute") ? [{ value: "local", label: t("import.local.enable") }] : []),
    { value: "url", label: t("import.url.title") },
    ...(canReadNodes ? [{ value: "runtime", label: t("import.runtime.title") }] : []),
  ];
  // A revoked node permission must unmount the picker immediately.
  const activeImportMethod = methods.some(option => option.value === importMethod) ? importMethod : "url";
  const loadNodeFile = drawerOpen && sourceTab === "custom" && activeImportMethod === "local";
  const fromRuntime = drawerOpen && sourceTab === "custom" && activeImportMethod === "runtime";
  const [selectedImage, setSelectedImage] = useState<NodeImageSelection>();
  const archive = useForm<NodeArchive>({ defaultValues: { node: "", path: "" } });
  const previous = useRef<{ fields: ArchiveImageMetadata & { image_ref: string }; url?: string } | null>(null);
  const clearPreview = useCallback(() => {
    if (!previous.current) return;
    const { fields, url } = previous.current;
    previous.current = null;
    for (const key of archiveFields) {
      if (fields[key] !== undefined && form.getValues(key) === fields[key]) form.setValue(key, imageImportDefaults[key]);
    }
    if (url) {
      const sources: string[] = form.getValues("registry_sources") ?? [];
      form.setValue("registry_sources", sources.filter(source => source !== url));
    }
  }, [form]);
  function clearRuntimeSelection() {
    setSelectedImage(undefined);
    clearPreview();
    for (const key of archiveFields) form.setValue(key, imageImportDefaults[key]);
  }
  const prefill = (ref: string, metadata?: ArchiveImageMetadata, url?: string) => {
    clearPreview();
    const fields = { ...metadata, image_ref: ref };
    for (const key of archiveFields) {
      const value = fields[key];
      if (value !== undefined) form.setValue(key, value);
    }
    const sources: string[] = form.getValues("registry_sources") ?? [];
    const addedURL = url && !sources.includes(url) ? url : undefined;
    if (addedURL) form.setValue("registry_sources", [...sources, addedURL]);
    previous.current = { fields, url: addedURL };
  };
  useEffect(() => {
    if (!drawerOpen) {
      clearPreview();
      form.clearErrors("root.server");
      setImportMethod("local");
      setSourceDraft("");
      setSelectedImage(undefined);
      archive.reset();
    }
  }, [drawerOpen, archive, clearPreview, form]);
  const [sources, engine, framework, frameworkVersion] = useWatch({
    control: form.control, name: ["registry_sources", "engine", "framework", "framework_version"],
  });
  const runtimeReady = selectedImage && engine && framework && frameworkVersion.trim();
  const access = useOutboundHostAccess(sources.filter(isArchiveURL), drawerOpen && !fromRuntime && actions.has("server.configure"));
  const saving = useRef(false);
  const save = async () => {
    if (!drawerOpen) return;
    if (saving.current || importing || previewing || (fromRuntime && !runtimeReady)) return;
    saving.current = true;
    setSavePhase("validating");
    try {
      if (loadNodeFile && !(await archive.trigger())) return;
      await formSubmit(form, () => formElement.current, async values => {
        setSavePhase("authorizing");
        const file = loadNodeFile ? archive.getValues() : undefined;
        if (!fromRuntime) await access.authorize();
        await importCustom(values, fromRuntime ? selectedImage : file);
      })();
    } catch { /* The form and permission control retain their own errors. */ }
    finally { saving.current = false; setSavePhase("idle"); }
  };
  const addSources = (parts: string[]) => {
    form.setValue("registry_sources", [...new Set([...form.getValues("registry_sources"), ...parts.filter(Boolean)])]);
  };
  useEffect(() => {
    if (!drawerOpen || engines) return;
    let alive = true;
    setEnginesError(null);
    api
      .imageEngines()
      .then((options) => alive && setEngines(options.items))
      .catch((error: unknown) => {
        if (alive) setEnginesError(error instanceof Error ? error.message : String(error));
      });
    return () => {
      alive = false;
    };
  }, [drawerOpen, engines]);
  const engineOptions = (engines ?? []).map((option) => ({ value: option.name, label: option.label }));
  return (
    <SideDrawer className="image-typography" title={t(`import.title.${sourceTab}`)} open={drawerOpen} onClose={onClose} busy={savePhase !== "idle" || importing}>
      <div className="grid min-w-0 gap-5">
        {sourceTab === "community" && (
          <ImageCommunityBrowser
            onPick={(pick) => {
              form.setValue("image_ref", pick.imageRef);
              form.setValue("engine", pick.engine ?? "");
              form.setValue("framework", pick.framework ?? "");
              form.setValue("engine_version", pick.engineVersion ?? "");
              form.setValue("framework_version", pick.frameworkVersion ?? "");
              form.setValue("arch", pick.arch || "multi");
              form.setValue("rolling_tag", pick.rollingTag);
            }}
          />
        )}
        {sourceTab === "custom" && (
          <div className="grid gap-2">
            <label htmlFor="image-import-method">{t("import.method")}</label>
            <OptionSelect
              id="image-import-method"
              aria-label={t("import.method")}
              value={activeImportMethod}
              onChange={method => {
                if (method === "runtime" || fromRuntime) clearRuntimeSelection();
                else clearPreview();
                setSourceDraft("");
                setImportMethod(method);
              }}
              disabled={importing || savePhase !== "idle"}
              options={methods}
            />
          </div>
        )}
        <fieldset disabled={importing || savePhase !== "idle"}>
          {fromRuntime ? (
            <RuntimeImagePicker disabled={importing || savePhase !== "idle"}
              onClear={clearRuntimeSelection}
              onSelect={(selection, metadata) => { prefill(selection.ref, metadata); setSelectedImage(selection); }} />
          ) : loadNodeFile ? (
            <ImageNodeArchiveFields
              archive={archive}
              busy={previewing}
              setBusy={setPreviewing}
              onPick={prefill}
              onInvalidate={clearPreview}
            />
          ) : drawerOpen && (
            <ImageArchiveURLImport
              setBusy={setPreviewing}
              showTitle={sourceTab === "community"}
              versions={versions}
              onMatched={onArchiveURLMatched}
              onInvalidate={clearPreview}
              onPrefill={preview => {
                const ref = preview.repo_tags[0];
                prefill(ref, preview.metadata_by_tag?.[ref], preview.url);
              }}
            />
          )}
        </fieldset>
        {!fromRuntime && <Notice title={t("import.customNotice")}>{t("import.customDescription")}</Notice>}
        <form ref={formElement} noValidate onSubmit={event => { event.preventDefault(); void save(); }}>
          <fieldset className="grid min-w-0 gap-4" disabled={authorizing || importing}>
            <FormField control={form.control} name="series_name" label={t("import.seriesName")}>
              {field => <Input {...field} placeholder={t("import.seriesNamePlaceholder")} />}
            </FormField>
            <div hidden={fromRuntime}>
              <FormField control={form.control} name="image_ref" label={t("import.imageRef")} required
                rules={{ required: t("import.imageRefRequired"), validate: value => hasExplicitTag(value.trim()) || t("import.tagRequired") }}>
                {field => <Input {...field} placeholder="registry.example/team/image:v1" />}
              </FormField>
            </div>
            <div className="grid gap-4 sm:grid-cols-2">
              <div className="grid content-start gap-2">
                <FormField control={form.control} name="engine" label={t("import.engine")} required rules={{ required: t("import.engineRequired") }}>
                  {field => <OptionSelect {...field} aria-label={t("import.engine")} placeholder={t("import.enginePlaceholder")} clearable
                    aria-busy={engines === null && !enginesError} options={engineOptions} />}
                </FormField>
                {engines === null && !enginesError && <Spinner label={t("common:picker.loading")} />}
                {enginesError && <Notice title={t("import.enginesFailed")} tone="danger">{enginesError}</Notice>}
              </div>
              <FormField control={form.control} name="engine_version" label={t("import.engineVersion")}>
                {field => <Input {...field} placeholder={t("import.exampleEngineVersion")} />}
              </FormField>
              <FormField control={form.control} name="framework" label={t("import.framework")} required rules={{ required: t("import.frameworkRequired") }}>
                {field => <OptionSelect {...field} aria-label={t("import.framework")} placeholder={t("import.frameworkPlaceholder")} clearable options={frameworks} />}
              </FormField>
              <FormField control={form.control} name="framework_version" label={t("import.frameworkVersion")} required
                rules={{ validate: value => Boolean(value.trim()) || t("import.frameworkVersionRequired") }}>
                {field => <Input {...field} placeholder={t("import.exampleFrameworkVersion")} />}
              </FormField>
              <FormField control={form.control} name="arch" label={t("import.hostArch")}>
                {field => <OptionSelect {...field} aria-label={t("import.hostArch")} options={["multi", "amd64", "arm64"].map(value => ({ value, label: value }))} />}
              </FormField>
              <FormField control={form.control} name="rolling_tag" label={t("import.rollingTag")} description={<HelpTip content={t("import.rollingTagHelp")} />}>
                {field => <Switch id={field.id} name={field.name} inputRef={field.ref} checked={field.value} label={t("import.rollingTag")} labelVisibility="sr-only" onCheckedChange={field.onChange} />}
              </FormField>
            </div>
            {!fromRuntime && <>
              <FormField control={form.control} name="registry_sources" label={t("import.registrySources")} description={<HelpTip content={t("import.registrySourcesHelp")} />}>
                {field => <Combobox multiple value={field.value} onValueChange={field.onChange} open={false}
                  inputValue={sourceDraft} onInputValueChange={text => {
                    const parts = text.split(/[,\s]+/);
                    setSourceDraft(parts.pop() ?? "");
                    if (parts.length) addSources(parts);
                  }}>
                  <ComboboxChips className="min-w-0">
                    {field.value.map(source => <ComboboxChip key={source} removeAriaLabel={`${t("common:actions.remove")} ${source}`}>{source}</ComboboxChip>)}
                    <ComboboxChipsInput id={field.id} ref={field.ref} aria-label={t("import.registrySources")} aria-describedby={field["aria-describedby"]}
                      placeholder="https://containerimages.example/runner.tar" onKeyDown={event => {
                        if (event.key === "Enter" && !event.nativeEvent.isComposing) {
                          event.preventDefault();
                          if (sourceDraft) addSources([sourceDraft]);
                          setSourceDraft("");
                        }
                      }} onBlur={() => {
                        if (sourceDraft) addSources([sourceDraft]);
                        setSourceDraft("");
                        field.onBlur();
                      }} />
                  </ComboboxChips>
                </Combobox>}
              </FormField>
              <OutboundHostAccess access={access} />
            </>}
            {form.formState.errors.root?.server?.message && <Notice role="alert" tone="danger" title={form.formState.errors.root.server.message} />}
            <Button type="submit" className="justify-self-start" variant="primary" disabled={previewing || (fromRuntime && !runtimeReady)} aria-busy={importing || authorizing} loading={importing || authorizing}>
              {t("import.addImage")}
            </Button>
          </fieldset>
        </form>
      </div>
    </SideDrawer>
  );
}
