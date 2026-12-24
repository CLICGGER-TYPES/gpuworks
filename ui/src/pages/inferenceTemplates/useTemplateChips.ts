import { useState } from "react";
import { api, type DetectedTemplateChip, type InferenceTemplateChip } from "../../api";
import { chipKey, normalizeCatalogChip, reconcileWatchedChips } from "../inferenceTemplateFlat";

const hypotheticalKey = "gpuworks.inferenceTemplates.hypotheticalChips";
const customChipsKey = "gpuworks.inferenceTemplates.customChips";

function saveChipList(storageKey: string, chips: DetectedTemplateChip[]) {
  try {
    localStorage.setItem(storageKey, JSON.stringify(chips));
  } catch {
    // Ignore storage quota or private-mode errors so catalog browsing never breaks.
  }
}

function loadChipList(storageKey: string): DetectedTemplateChip[] {
  try {
    const parsed = JSON.parse(localStorage.getItem(storageKey) || "[]") as DetectedTemplateChip[];
    return Array.isArray(parsed) ? parsed.filter((item) => item?.vendor && item?.name) : [];
  } catch {
    return [];
  }
}

function saveHypotheticalChips(chips: DetectedTemplateChip[]) {
  saveChipList(hypotheticalKey, chips);
}

export function loadHypotheticalChips(): DetectedTemplateChip[] {
  return loadChipList(hypotheticalKey);
}

function saveCustomChips(chips: DetectedTemplateChip[]) {
  saveChipList(customChipsKey, chips);
}

export function loadCustomChips(): DetectedTemplateChip[] {
  return loadChipList(customChipsKey);
}

export function useTemplateChips() {
  const [chips, setChips] = useState<DetectedTemplateChip[]>([]);
  const [savedCustomChips, setSavedCustomChips] = useState<DetectedTemplateChip[]>([]);
  const [catalogChips, setCatalogChips] = useState<InferenceTemplateChip[]>([]);
  const [detectedKeys, setDetectedKeys] = useState<Set<string>>(new Set());
  const [chipsReady, setChipsReady] = useState(false);

  async function loadChips(isCurrent: () => boolean) {
    const [detected, available] = await Promise.all([api.detectedInferenceTemplateChips(), api.inferenceTemplateChips()]);
    if (!isCurrent()) return;
    setCatalogChips(available.items);
    const nextDetectedKeys = new Set(detected.items.map(chipKey));
    setDetectedKeys(nextDetectedKeys);
    const stored = loadHypotheticalChips();
    const { watched, keyMigrations, changed } = await reconcileWatchedChips(stored, available.items, api.resolveInferenceTemplateChip);
    if (!isCurrent()) return;
    if (changed) {
      saveHypotheticalChips(watched);
    }
    const catalogKeySet = new Set(available.items.map((item) => chipKey(normalizeCatalogChip(item))));
    const storedCustom = loadCustomChips();
    // Backfill any previously watched custom models into the standalone custom library.
    const customSeedMap = new Map<string, DetectedTemplateChip>();
    for (const item of storedCustom) {
      customSeedMap.set(chipKey(item), { ...item, source: "custom" });
    }
    let seededFromWatched = false;
    for (const item of watched) {
      const key = chipKey(item);
      if (item.source === "custom" && !catalogKeySet.has(key) && !customSeedMap.has(key)) {
        customSeedMap.set(key, { ...item, source: "custom" });
        seededFromWatched = true;
      }
    }
    const customRecon = await reconcileWatchedChips([...customSeedMap.values()], available.items, api.resolveInferenceTemplateChip);
    if (!isCurrent()) return;
    const nextCustom = customRecon.watched
      .filter((item) => !catalogKeySet.has(chipKey(item)))
      .map((item) => ({ ...item, source: "custom" as const }));
    if (customRecon.changed || seededFromWatched || nextCustom.length !== storedCustom.length) {
      saveCustomChips(nextCustom);
    }
    setSavedCustomChips(nextCustom);
    const combined = [...watched, ...detected.items];
    const unique = new Map(combined.map((chip) => [chipKey(chip), chip]));
    const nextChips = [...unique.values()];
    setChips(nextChips);
    setChipsReady(true);
    return {
      pool: [...nextChips, ...nextCustom, ...available.items.map(normalizeCatalogChip)],
      migrations: { ...customRecon.keyMigrations, ...keyMigrations },
    };
  }

  function saveChips(selected: DetectedTemplateChip[], nextCustom?: DetectedTemplateChip[]) {
    const next = selected.filter(chip => !detectedKeys.has(chipKey(chip)));
    saveHypotheticalChips(next);
    if (nextCustom) {
      const catalogKeySet = new Set(catalogChips.map((item) => chipKey(normalizeCatalogChip(item))));
      const cleanedCustom = nextCustom
        .filter((chip) => !catalogKeySet.has(chipKey(chip)))
        .map((chip) => ({ ...chip, source: "custom" as const }));
      saveCustomChips(cleanedCustom);
      setSavedCustomChips(cleanedCustom);
    }
    setChips(current => [...next, ...current.filter(chip => detectedKeys.has(chipKey(chip)))]);
    return new Set([...detectedKeys, ...next.map(chipKey)]);
  }

  return { chips, chipsReady, savedCustomChips, catalogChips, detectedKeys, loadChips, saveChips };
}
