import type { TFunction } from "i18next";
import type { DetectedTemplateChip, GPUPredicate, InferenceSpec, InferenceTemplate, InferenceTemplateChip, TemplateChipResolution } from "../api";
import type { OperationType } from "../inferenceApi";
import { operationTypesOf } from "../modelInference";

export function predicateLabel(spec: { gpus: GPUPredicate }) {
  const parts = [spec.gpus.vendor.toUpperCase()];
  if (spec.gpus.cc) parts.push(`CC ${spec.gpus.cc}`);
  if (spec.gpus.name) parts.push(spec.gpus.name);
  if (spec.gpus.arch_id) parts.push(`arch ${spec.gpus.arch_id}`);
  return parts.join(" · ");
}

export function templateChannelLabel(channel: string) {
  return channel.charAt(0).toUpperCase() + channel.slice(1);
}

export function specChoiceLabel(spec: InferenceSpec, t: TFunction<"inferenceTemplates">) {
  const source = t(spec.source === "user" ? "flat.userSource" : "flat.builtInSource");
  return [source, spec.name, spec.catalog_channel, spec.catalog_version].filter(Boolean).join(" · ");
}

/** The spec's human-written name in the page's language, falling back to the
 * other language and then to the spec id. The names are catalog data written
 * per locale; nothing here derives a name. */
export function specDisplayName(spec: Pick<InferenceSpec, "name" | "display_name_zh_cn" | "display_name_en">, language: string) {
  const zh = spec.display_name_zh_cn?.trim();
  const en = spec.display_name_en?.trim();
  return (language.toLowerCase().startsWith("zh") ? zh || en : en || zh) || spec.name;
}

export function templateModelOperations(model: InferenceTemplate): OperationType[] {
  return operationTypesOf(model.specs.flatMap((spec) => spec.api?.operations ?? []));
}

/** @deprecated kept for consumers of the pre-operation catalog helper. */

function compactParameterCount(value?: string) {
  if (!value) return "";
  const scale = value.match(/(?:^|\s)(\d+(?:\.\d+)?\s*[BMKT])(?=\s|$|[·(),])/i)?.[1];
  if (scale) return scale.replace(/\s+/g, "").toUpperCase();
  return value.length <= 24 ? value : "";
}

function compactArchitecture(value?: string) {
  if (!value) return "";
  if (/mixture.of.experts|\bmoe\b|routed experts?/i.test(value)) return "moe";
  if (value.length <= 24 && !value.includes(";")) return value;
  if (/conditionalgeneration|vision|multimodal/i.test(value)) return "multimodal";
  if (/causallm/i.test(value)) return "causal LM";
  return "";
}

export function compactModelMetadata(model: InferenceTemplate) {
  return [compactParameterCount(model.parameter_count), compactArchitecture(model.architecture), model.context_length ? `${model.context_length.toLocaleString()} ctx` : ""].filter(Boolean).join(" · ");
}

export function chipKey(chip: DetectedTemplateChip): string {
  if (chip.key) return chip.key;
  return [chip.vendor.trim().toLowerCase(), chip.name.trim(), chip.cc || "", chip.arch_id?.trim().toLowerCase() || ""].join("\u0000");
}

// Renders server-supplied display_name (hardwarecatalog.DisplayName). The
// fallback is purely vendor-agnostic so no brand/sub-brand regexes or arch
// rules are duplicated in TypeScript.
export function chipDisplayLabel(chip: Pick<DetectedTemplateChip, "vendor" | "name" | "display_name">): string {
  const display = chip.display_name?.trim();
  if (display) return display;
  const rawName = chip.name.trim();
  if (rawName) return rawName;
  return chip.vendor.trim().toUpperCase() || "GPU";
}

export function normalizeCatalogChip(chip: InferenceTemplateChip): DetectedTemplateChip {
  return {
    ...(chip.key ? { key: chip.key } : {}),
    vendor: chip.vendor,
    name: chip.name,
    ...(chip.display_name ? { display_name: chip.display_name } : {}),
    cc: chip.cc == null ? undefined : String(chip.cc),
    arch_id: chip.arch_id,
    ...(chip.architecture ? { architecture: chip.architecture } : {}),
  };
}

export type ChipResolverFn = (params?: {
  vendor?: string;
  name?: string;
  cc?: string;
  arch_id?: string;
}) => Promise<TemplateChipResolution>;

/**
 * Reconciles locally stored watched chips against the server catalog by key.
 * Pre-v1 entries (shipped in v26.11/v26.12 without a v1~ key) are upgraded
 * through the server resolver so neither brand tables nor key derivation are
 * duplicated in TypeScript. Detected overlaps are preserved in storage so
 * watched chips survive a node going offline.
 */
export async function reconcileWatchedChips(
  stored: DetectedTemplateChip[],
  catalog: InferenceTemplateChip[],
  resolveChip?: ChipResolverFn,
): Promise<{ watched: DetectedTemplateChip[]; keyMigrations: Record<string, string>; changed: boolean }> {
  const catalogByKey = new Map(catalog.map(normalizeCatalogChip).map((item) => [chipKey(item), item]));
  const watched: DetectedTemplateChip[] = [];
  const seenKeys = new Set<string>();
  const keyMigrations: Record<string, string> = {};
  let changed = false;

  for (const raw of stored) {
    if (!raw?.vendor || !raw?.name) {
      changed = true;
      continue;
    }
    const oldKey = chipKey(raw);
    let resolved: DetectedTemplateChip;

    if (raw.key?.startsWith("v1~")) {
      const catHit = catalogByKey.get(raw.key);
      resolved = catHit ? { ...catHit } : { ...raw, source: raw.source ?? "custom" };
      if (catHit && (catHit.display_name !== raw.display_name || catHit.architecture !== raw.architecture)) {
        changed = true;
      }
    } else {
      // Legacy v26.11/v26.12 entry without a v1~ key: ask the server to canonicalize it.
      resolved = raw;
      if (resolveChip) {
        try {
          const res = await resolveChip({
            vendor: raw.vendor,
            name: raw.name,
            cc: raw.cc,
            arch_id: raw.arch_id,
          });
          if ((res.status === "catalog_match" || res.status === "detected_duplicate") && res.suggested_chip) {
            resolved = normalizeCatalogChip(res.suggested_chip);
            changed = true;
          } else if ((res.status === "custom_valid" || res.status === "detected_duplicate") && res.chip) {
            resolved = { ...res.chip, source: "custom" };
            changed = true;
          }
        } catch {
          // Keep the original entry when the server is unreachable so user preferences are not lost.
        }
      }
    }

    const nextKey = chipKey(resolved);
    if (nextKey !== oldKey) {
      keyMigrations[oldKey] = nextKey;
      changed = true;
    }
    if (seenKeys.has(nextKey)) {
      changed = true;
      continue;
    }
    seenKeys.add(nextKey);
    watched.push(resolved);
  }
  return { watched, keyMigrations, changed };
}

/**
 * Maps a URL ?chip= parameter (canonical v1~ key, or legacy v26.11/v26.12
 * NUL-delimited tuple resolved through the server) onto an entry in chips.
 */
export async function resolveChipURLParam(
  param: string,
  chips: DetectedTemplateChip[],
  resolveChip?: ChipResolverFn,
): Promise<DetectedTemplateChip | undefined> {
  if (!param) return undefined;
  const direct = chips.find((chip) => chipKey(chip) === param);
  if (direct) return direct;
  if (param.includes("\u0000") && resolveChip) {
    const [vendor = "", name = "", cc = "", arch_id = ""] = param.split("\u0000");
    if (!name) return undefined;
    try {
      const res = await resolveChip({
        vendor: vendor || undefined,
        name,
        cc: cc || undefined,
        arch_id: arch_id || undefined,
      });
      const canonicalKey = res.suggested_chip?.key || res.chip?.key;
      if (canonicalKey) {
        return chips.find((chip) => chipKey(chip) === canonicalKey);
      }
    } catch {
      return undefined;
    }
  }
  return undefined;
}

export interface EditError { message: string; line?: number }

// Server YAML errors carry a line number and Go decoding noise; keep the
// reason and the line, drop the internals.
export function editErrorOf(raw: string): EditError {
  const line = /line (\d+)/i.exec(raw)?.[1];
  const cleaned = raw
    .replace(/^parse inference catalog YAML:\s*/i, "")
    .replace(/^yaml:\s*/i, "")
    .replace(/^unmarshal errors:\s*/i, "")
    .replace(/\s*in type [A-Za-z0-9_.]+\s*$/i, "")
    .trim();
  return { message: cleaned || raw, line: line ? Number(line) : undefined };
}

// The edited document's target identity: the first top-level model entry.
// Saving retargets the import onto this id, so a change from the loaded
// model_id is what the overwrite confirmation keys on. The server writes the
// models list indented, a hand-written document often does not, so the entry
// is found either right under the "models:" key at any indentation or as an
// unindented list item; whichever comes first in the text wins.
const yamlModelIDValue = String.raw`model_id:\s*(?:"([^"]+)"|'([^']+)'|(\S+))`;
const yamlModelIDPatterns = [
  new RegExp(String.raw`^models:[ \t]*\r?\n(?:[ \t]*(?:#.*)?\r?\n)*[ \t]*-[ \t]+${yamlModelIDValue}`, "m"),
  new RegExp(String.raw`^-[ \t]+${yamlModelIDValue}`, "m"),
];
export function yamlModelID(source: string): string | undefined {
  const matches = yamlModelIDPatterns.map((pattern) => pattern.exec(source)).filter((match): match is RegExpExecArray => match !== null);
  matches.sort((left, right) => left.index - right.index);
  return matches[0]?.slice(1).find(Boolean);
}
