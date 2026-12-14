import type { DetectedTemplateChip, InferenceTemplateChip } from "../../api";
import { vendorName } from "../../vendorName";
import { chipDisplayLabel, chipKey } from "../inferenceTemplateFlat";

export function customChipFieldChanged(prev: DetectedTemplateChip, next: DetectedTemplateChip): boolean {
  return (
    prev.name !== next.name ||
    (prev.display_name ?? "") !== (next.display_name ?? "") ||
    (prev.cc ?? "") !== (next.cc ?? "") ||
    (prev.arch_id ?? "") !== (next.arch_id ?? "") ||
    (prev.architecture ?? "") !== (next.architecture ?? "")
  );
}

export function chipSelectionChanged(
  nextList: DetectedTemplateChip[],
  prevByKey: Map<string, DetectedTemplateChip>,
  customDrafts: Map<string, DetectedTemplateChip>,
): boolean {
  if (nextList.length !== prevByKey.size) return true;
  return nextList.some((chip) => {
    const key = chipKey(chip);
    const prev = prevByKey.get(key);
    if (!prev) return true;
    return customDrafts.has(key) && customChipFieldChanged(prev, chip);
  });
}

export function filterPickerChips(
  chips: DetectedTemplateChip[],
  needle: string,
  activeVendor: string,
  catalogByKey: Map<string, InferenceTemplateChip>,
  t: (key: string, options?: Record<string, unknown>) => string,
): DetectedTemplateChip[] {
  return chips.filter((chip) => {
    if (!needle) return chip.vendor === activeVendor;
    const catalogMeta = catalogByKey.get(chipKey(chip));
    const haystack = [
      chipDisplayLabel(chip),
      chip.name,
      chip.architecture ?? catalogMeta?.architecture ?? "",
      chip.arch_id ?? "",
      ...(catalogMeta?.aliases ?? []),
      vendorName(chip.vendor, t),
    ].join(" ").toLowerCase();
    return haystack.includes(needle);
  });
}

export function groupPickerChips(
  shown: DetectedTemplateChip[],
  needle: string,
  detectedKeys: Set<string>,
  catalogByKey: Map<string, InferenceTemplateChip>,
  customGroupTitle: string,
): Array<{ title: string; items: DetectedTemplateChip[] }> {
  const customItems: DetectedTemplateChip[] = [];
  const regularItems: DetectedTemplateChip[] = [];
  for (const chip of shown) {
    const key = chipKey(chip);
    if (chip.source === "custom" && !detectedKeys.has(key) && !catalogByKey.has(key)) {
      customItems.push(chip);
    } else {
      regularItems.push(chip);
    }
  }
  const groups: Array<{ title: string; items: DetectedTemplateChip[] }> = [];
  if (customItems.length > 0) {
    groups.push({ title: customGroupTitle, items: customItems });
  }
  if (!needle) {
    const archMap = new Map<string, DetectedTemplateChip[]>();
    for (const chip of regularItems) {
      const arch = chip.architecture || catalogByKey.get(chipKey(chip))?.architecture || "";
      archMap.set(arch, [...(archMap.get(arch) ?? []), chip]);
    }
    if (archMap.size > 1) {
      for (const [arch, items] of archMap.entries()) {
        groups.push({ title: arch, items });
      }
    } else if (regularItems.length > 0) {
      groups.push({ title: "", items: regularItems });
    }
  } else if (regularItems.length > 0) {
    groups.push({ title: "", items: regularItems });
  }
  return groups;
}
