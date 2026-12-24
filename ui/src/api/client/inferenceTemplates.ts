import { getJSON, listQueryString, sendJSON, type List, type ListQuery } from "../http";
import type { TemplateWeightModels, WeightSourceProbe } from "../models";
import type { DetectedTemplateChip, InferenceSpec, InferenceTemplate, InferenceTemplateChip, InferenceTemplateDetail, InferenceTemplateImportResult, InferenceTemplateIndex, InferenceTemplateOrganizations, InferenceTemplatePage, InferenceTemplateSummary, OnlineTemplates, OfficialInferenceCatalogResult, TemplateChipResolution, WeightSource } from "../inferenceTemplates";
import { getText, sendFile } from "./transport";
import { downloadFile } from "../../apiFiles";

type OnlineSelection = { model_id: string; spec_name: string; package_digest: string };

function channelURL(channel: string) {
  return `/api/v1/inference-templates/channels/${encodeURIComponent(channel)}`;
}

export const inferenceTemplatesApi = {
  templateChannels: (signal?: AbortSignal) =>
    getJSON<{ channels: string[]; default_channel: string }>("/api/v1/inference-templates/channels", signal),
  onlineTemplates: (channel: string, signal?: AbortSignal) =>
    getJSON<OnlineTemplates>(channelURL(channel), signal),
  onlineTemplateDetail: (channel: string, selection: OnlineSelection, signal?: AbortSignal) =>
    getJSON<InferenceTemplate>(`${channelURL(channel)}/spec?${new URLSearchParams(selection)}`, signal),
  importOnlineTemplate: (channel: string, selection: OnlineSelection, overwrite: boolean) =>
    sendJSON<{ template_id: number; spec_name: string; channel: string; version: string }>(
      "POST", channelURL(channel), { ...selection, overwrite },
    ),
  exportInferenceTemplate: (modelID: string, spec?: { source: string; name: string }) => {
    const query = new URLSearchParams({ model_id: modelID });
    if (spec) {
      query.set("spec_source", spec.source);
      query.set("spec_name", spec.name);
    }
    return downloadFile(`/api/v1/inference-templates/export?${query}`, { fallbackName: "template.gpuworks-catalog.tar.gz" });
  },
  templateWeightModels: (templateID: number, specSource: string, specName: string) =>
    getJSON<TemplateWeightModels>(
      `/api/v1/inference-templates/weight-models?${new URLSearchParams({ template_id: String(templateID), spec_source: specSource, spec_name: specName })}`,
    ),
  probeWeightSource: (templateID: number, specSource: string, specName: string, source: WeightSource, signal?: AbortSignal) =>
    getJSON<WeightSourceProbe>(
      `/api/v1/inference-templates/weight-source-probe?${new URLSearchParams({
        template_id: String(templateID), spec_source: specSource, spec_name: specName, provider: source.provider, repo_id: source.repo_id,
        ...(source.revision ? { revision: source.revision } : {}), ...(source.subfolder ? { subfolder: source.subfolder } : {}),
      })}`,
      signal,
    ),
  inferenceTemplates: (query: ListQuery) =>
    getJSON<InferenceTemplatePage>(`/api/v1/inference-templates?${listQueryString(query)}`),
  inferenceTemplateIndex: (scope?: { vendor: string; node_uuid?: string }) =>
    getJSON<InferenceTemplateIndex>(`/api/v1/inference-templates/index${scope ? `?${new URLSearchParams({ compatibility: "detected", vendor: scope.vendor, ...(scope.node_uuid ? { node_uuid: scope.node_uuid } : {}) })}` : ""}`),
  relatedInferenceTemplates: (modelID: string, signal?: AbortSignal) =>
    getJSON<InferenceTemplateIndex>(`/api/v1/inference-templates/index?${new URLSearchParams({ related_to: modelID })}`, signal),
  inferenceTemplateOrganizations: (query = "") =>
    getJSON<InferenceTemplateOrganizations>(
      `/api/v1/inference-templates/organizations${query}`,
    ),
  inferenceTemplate: (modelID: string) =>
    getJSON<InferenceTemplateDetail>(
      `/api/v1/inference-templates/model/${modelID.split("/").map(encodeURIComponent).join("/")}`,
    ),
  // The flat YAML the template editor shows. The server writes it from the
  // types the import endpoint reads, so saving it unchanged is lossless;
  // Only the preview selects one spec. Editing still reads the whole source.
  inferenceTemplateYAML: (modelID: string, specSource?: string, specName?: string) =>
    getText(
      `/api/v1/inference-templates/yaml?${new URLSearchParams({
        model_id: modelID, ...(specSource ? { spec_source: specSource } : {}), ...(specName ? { spec_name: specName } : {}),
      })}`,
    ),
  inferenceTemplateChips: () =>
    getJSON<List<InferenceTemplateChip>>("/api/v1/inference-templates/chips"),
  resolveInferenceTemplateChip: (
    params?: { vendor?: string; name?: string; cc?: string; arch_id?: string },
    signal?: AbortSignal,
  ) => {
    const query = new URLSearchParams();
    if (params?.vendor) query.set("vendor", params.vendor);
    if (params?.name) query.set("name", params.name);
    if (params?.cc) query.set("cc", params.cc);
    if (params?.arch_id) query.set("arch_id", params.arch_id);
    const qs = query.toString();
    return getJSON<TemplateChipResolution>(`/api/v1/inference-templates/chips/resolve${qs ? `?${qs}` : ""}`, signal);
  },
  inferenceTemplateSchema: () =>
    getJSON<unknown>("/api/v1/inference-templates/schema"),
  detectedInferenceTemplateChips: () =>
    getJSON<List<DetectedTemplateChip>>("/api/v1/inference-templates/my-chips"),
  inferenceTemplateSummary: (query = "") =>
    getJSON<InferenceTemplateSummary>(
      `/api/v1/inference-templates/summary${query}`,
    ),
  cloneInferenceTemplate: (
    sourceModelID: string,
    modelID?: string,
    displayTitle?: string,
    spec?: Pick<InferenceSpec, "source" | "name">,
  ) =>
    sendJSON<InferenceTemplate>("POST", "/api/v1/inference-templates/clone", {
      source_model_id: sourceModelID,
      model_id: modelID,
      display_title: displayTitle,
      ...(spec && { spec_source: spec.source, spec_name: spec.name }),
    }),
  // The official catalog comes from the distribution channel; the request has no body.
  syncInferenceTemplates: () =>
    sendJSON<OfficialInferenceCatalogResult>("POST", "/api/v1/inference-templates/sync"),
  // An official catalog package uploaded for a server that cannot reach the channel.
  uploadOfficialInferenceCatalog: (file: File) =>
    sendFile<OfficialInferenceCatalogResult>("/api/v1/inference-templates/official", file),
  saveDeploymentCopy: (id: number, file: File, saveToken: string) =>
    sendFile<InferenceTemplateImportResult>("/api/v1/inference-templates/import?from_deployment=" + id, file, saveToken),
  importInferenceTemplates: (file: File, overwrite = false) =>
    sendFile<InferenceTemplateImportResult>(
      `/api/v1/inference-templates/import${overwrite ? "?overwrite=true" : ""}`,
      file,
    ),
  deleteInferenceTemplate: (modelID: string) =>
    sendJSON<{ deleted: boolean; model_deleted: boolean }>("DELETE", `/api/v1/inference-templates?model_id=${encodeURIComponent(modelID)}`),
  deleteInferenceTemplateSpec: (modelID: string, spec: string) =>
    sendJSON<{ deleted: boolean; model_deleted: boolean }>(
      "DELETE",
      `/api/v1/inference-templates/spec?model_id=${encodeURIComponent(modelID)}&spec=${encodeURIComponent(spec)}&keep_template=true`,
    ),
};
