import { useEffect, useMemo, useState } from "react";
import { useTranslation } from "react-i18next";
import { HugeiconsIcon } from "@hugeicons/react";
import ArrowLeft02 from "@hugeicons/core-free-icons/ArrowLeft02Icon";
import { api, type DetectedTemplateChip, type InferenceTemplateChip, type TemplateChipVendorProfile } from "../../api";
import { Dialog, DialogContent, DialogHeader, DialogTitle, DialogFooter } from "../../components/ui/dialog";
import { Button } from "../../components/ui/button";
import { Checkbox } from "../../components/ui/checkbox";
import { Input } from "../../components/ui/input";
import VendorLogo from "../../components/VendorLogo";
import { confirm } from "../../ui-kit/feedback";
import { useVendorDictionary } from "../../hooks/useVendorDictionary";
import { compareVendors } from "../../vendors";
import { vendorName } from "../../vendorName";
import { chipDisplayLabel, chipKey, normalizeCatalogChip } from "../inferenceTemplateFlat";
import { CustomChipForm } from "./CustomChipForm";
import { TemplateChipPickerWatchedPane } from "./TemplateChipPickerWatchedPane";
import { chipSelectionChanged, filterPickerChips, groupPickerChips } from "./templateChipPickerModel";

export { normalizeCatalogChip };

export function TemplateChipPicker({
  catalog,
  existing,
  customChips: savedCustomChips = [],
  detectedKeys,
  vendorProfiles: initialProfiles,
  onClose,
  onApply,
}: {
  catalog: InferenceTemplateChip[];
  existing: DetectedTemplateChip[];
  customChips?: DetectedTemplateChip[];
  detectedKeys: Set<string>;
  vendorProfiles?: TemplateChipVendorProfile[];
  onClose: () => void;
  onApply: (
    chips: DetectedTemplateChip[],
    keyMigrations?: Record<string, string>,
    customChips?: DetectedTemplateChip[],
  ) => void;
}) {
  const { t } = useTranslation("inferenceTemplates");
  const vendorDict = useVendorDictionary();

  const [vendor, setVendor] = useState("");
  const [query, setQuery] = useState("");
  const [changes, setChanges] = useState<Map<string, boolean>>(new Map());
  const [selectionOrder, setSelectionOrder] = useState<string[]>(() =>
    existing.map(chipKey).filter((key) => !detectedKeys.has(key)),
  );
  const [customDrafts, setCustomDrafts] = useState<Map<string, DetectedTemplateChip>>(new Map());
  const [removedCustomKeys, setRemovedCustomKeys] = useState<Set<string>>(new Set());
  const [keyMigrations, setKeyMigrations] = useState<Record<string, string>>({});
  const [mode, setMode] = useState<"catalog" | "custom">("catalog");
  const [editingChip, setEditingChip] = useState<DetectedTemplateChip | undefined>(undefined);
  const [customInitVendor, setCustomInitVendor] = useState("");
  const [customInitName, setCustomInitName] = useState("");
  const [profiles, setProfiles] = useState<TemplateChipVendorProfile[]>(initialProfiles ?? []);
  const [profilesLoading, setProfilesLoading] = useState(false);
  const [profilesError, setProfilesError] = useState("");
  const [profileAttempt, setProfileAttempt] = useState(0);

  useEffect(() => {
    if (initialProfiles?.length) { setProfiles(initialProfiles); setProfilesLoading(false); setProfilesError(""); }
  }, [initialProfiles]);

  useEffect(() => {
    if (mode !== "custom" || profiles.length > 0) return;
    let active = true;
    setProfilesLoading(true);
    setProfilesError("");
    void api.resolveInferenceTemplateChip().then(
      (res) => {
        if (!active) return;
        setProfilesLoading(false);
        if (res.vendor_profiles?.length) { setProfiles(res.vendor_profiles); setProfilesError(""); }
        else setProfilesError("profiles_unavailable");
      },
      (reason) => {
        if (!active) return;
        setProfilesLoading(false);
        setProfilesError((reason as Error)?.message || "profiles_unavailable");
      },
    );
    return () => { active = false; };
  }, [mode, profiles.length, profileAttempt]);

  const catalogByKey = useMemo(() => {
    const map = new Map<string, InferenceTemplateChip>();
    for (const item of catalog) {
      map.set(chipKey(normalizeCatalogChip(item)), item);
    }
    return map;
  }, [catalog]);

  // Existing saved custom chip definitions (both watched and unwatched).
  const existingCustomByKey = useMemo(() => {
    const map = new Map<string, DetectedTemplateChip>();
    for (const item of savedCustomChips) {
      const key = chipKey(item);
      if (!catalogByKey.has(key)) {
        map.set(key, { ...item, source: "custom" });
      }
    }
    for (const item of existing) {
      const key = chipKey(item);
      if (item.source === "custom" && !catalogByKey.has(key) && !detectedKeys.has(key) && !map.has(key)) {
        map.set(key, { ...item, source: "custom" });
      }
    }
    return map;
  }, [savedCustomChips, existing, catalogByKey, detectedKeys]);

  // Merge catalog chips, existing saved/detected chips, unwatched custom definitions, and newly staged custom chips.
  const chips = useMemo(() => {
    const merged = new Map<string, DetectedTemplateChip>();
    for (const item of catalog) {
      const normalized = normalizeCatalogChip(item);
      merged.set(chipKey(normalized), normalized);
    }
    for (const item of existing) {
      const key = chipKey(item);
      if (removedCustomKeys.has(key)) continue;
      if (!merged.has(key)) {
        merged.set(key, { ...item, source: item.source ?? (detectedKeys.has(key) ? undefined : "custom") });
      }
    }
    for (const [key, item] of existingCustomByKey.entries()) {
      if (removedCustomKeys.has(key)) continue;
      if (!merged.has(key)) merged.set(key, item);
    }
    for (const [key, item] of customDrafts.entries()) {
      if (!removedCustomKeys.has(key)) merged.set(key, item);
    }
    return [...merged.values()];
  }, [catalog, existing, existingCustomByKey, removedCustomKeys, customDrafts, detectedKeys]);

  const vendors = useMemo(
    () => [...new Set(chips.map((chip) => chip.vendor))].sort(compareVendors),
    [chips, vendorDict],
  );
  const activeVendor = vendors.includes(vendor) ? vendor : vendors[0] || "";

  const existingByKey = useMemo(() => {
    const map = new Map<string, DetectedTemplateChip>();
    for (const item of existing) {
      const key = chipKey(item);
      if (!detectedKeys.has(key)) map.set(key, item);
    }
    return map;
  }, [existing, detectedKeys]);
  const existingKeys = useMemo(() => new Set(existingByKey.keys()), [existingByKey]);

  // Append any newly arrived existing chips into selectionOrder without reordering prior items.
  useEffect(() => {
    if (existingByKey.size === 0) return;
    setSelectionOrder((prev) => {
      const seen = new Set(prev);
      const added: string[] = [];
      for (const key of existingByKey.keys()) {
        if (!seen.has(key)) added.push(key);
      }
      return added.length > 0 ? [...prev, ...added] : prev;
    });
  }, [existingByKey]);

  const isSelected = (key: string) => {
    if (removedCustomKeys.has(key)) return false;
    if (changes.has(key)) return Boolean(changes.get(key));
    return existingKeys.has(key);
  };
  const setSelected = (key: string, checked: boolean) => {
    setChanges((current) => new Map(current).set(key, checked));
    setSelectionOrder((current) => {
      if (checked) {
        return current.includes(key) ? current : [...current, key];
      }
      return current.filter((item) => item !== key);
    });
  };

  const pending = useMemo(() => {
    const selectedByKey = new Map<string, DetectedTemplateChip>();
    for (const chip of chips) {
      const key = chipKey(chip);
      if (!detectedKeys.has(key) && isSelected(key)) {
        selectedByKey.set(key, chip);
      }
    }
    const ordered: DetectedTemplateChip[] = [];
    const emitted = new Set<string>();
    for (const key of selectionOrder) {
      const hit = selectedByKey.get(key);
      if (hit) {
        ordered.push(hit);
        emitted.add(key);
      }
    }
    for (const [key, chip] of selectedByKey.entries()) {
      if (!emitted.has(key)) ordered.push(chip);
    }
    return ordered;
  }, [chips, detectedKeys, changes, existingKeys, removedCustomKeys, selectionOrder]);

  const pendingCustomChips = useMemo(() => {
    const next = new Map<string, DetectedTemplateChip>();
    for (const [key, item] of existingCustomByKey.entries()) {
      if (removedCustomKeys.has(key) || catalogByKey.has(key)) continue;
      next.set(key, customDrafts.get(key) ?? item);
    }
    for (const [key, item] of customDrafts.entries()) {
      if (removedCustomKeys.has(key) || catalogByKey.has(key)) continue;
      next.set(key, { ...item, source: "custom" });
    }
    return [...next.values()];
  }, [existingCustomByKey, customDrafts, removedCustomKeys, catalogByKey]);

  const watchedGroups = useMemo(() => {
    const byVendor = new Map<string, DetectedTemplateChip[]>();
    for (const chip of pending) {
      byVendor.set(chip.vendor, [...(byVendor.get(chip.vendor) ?? []), chip]);
    }
    return [...byVendor.entries()]
      .sort(([a], [b]) => compareVendors(a, b))
      .map(([v, items]) => ({ vendor: v, items }));
  }, [pending, vendorDict]);
  const changed = useMemo(
    () =>
      Object.keys(keyMigrations).length > 0 ||
      chipSelectionChanged(pending, existingByKey, customDrafts) ||
      chipSelectionChanged(pendingCustomChips, existingCustomByKey, customDrafts),
    [pending, existingByKey, pendingCustomChips, existingCustomByKey, customDrafts, keyMigrations],
  );

  const needle = query.trim().toLowerCase();
  const shown = useMemo(
    () => filterPickerChips(chips, needle, activeVendor, catalogByKey, t),
    [chips, needle, activeVendor, catalogByKey, t],
  );

  // Group single-column options by custom first, then architecture when a vendor has multiple generations.
  const groupedShown = useMemo(
    () => groupPickerChips(shown, needle, detectedKeys, catalogByKey, t("chips.customGroup")),
    [shown, needle, detectedKeys, catalogByKey, t],
  );

  const openAddCustom = (prefillName = "", prefillVendor = "") => {
    setEditingChip(undefined);
    setCustomInitName(prefillName);
    setCustomInitVendor(prefillVendor);
    setMode("custom");
  };

  const openEditCustom = (chip: DetectedTemplateChip) => {
    setEditingChip(chip);
    setCustomInitName(chip.name);
    setCustomInitVendor(chip.vendor);
    setMode("custom");
  };

  const recordKeyMigration = (oldKey: string, nextKey: string) => {
    setKeyMigrations((prev) => {
      const next: Record<string, string> = {};
      let chained = false;
      for (const [from, to] of Object.entries(prev)) {
        if (to === oldKey) {
          chained = true;
          if (from !== nextKey) next[from] = nextKey;
        } else {
          next[from] = to;
        }
      }
      if (!chained && oldKey !== nextKey) {
        next[oldKey] = nextKey;
      }
      return next;
    });
  };

  const replaceStagedKey = (replacedKey: string, nextKey: string) => {
    setCustomDrafts((prev) => {
      if (!prev.has(replacedKey)) return prev;
      const copy = new Map(prev);
      copy.delete(replacedKey);
      return copy;
    });
    setRemovedCustomKeys((prev) => new Set(prev).add(replacedKey));
    setChanges((prev) => new Map(prev).set(replacedKey, false));
    recordKeyMigration(replacedKey, nextKey);
  };

  const handleSubmitCustom = (chip: DetectedTemplateChip, replacedKey?: string) => {
    const nextKey = chipKey(chip);
    // Preserve watched status when editing an existing custom model; brand-new custom models start watched.
    const shouldWatch = replacedKey
      ? isSelected(replacedKey) || (nextKey !== replacedKey && isSelected(nextKey))
      : true;
    if (replacedKey && replacedKey !== nextKey) {
      replaceStagedKey(replacedKey, nextKey);
    }
    setRemovedCustomKeys((prev) => {
      if (!prev.has(nextKey)) return prev;
      const copy = new Set(prev);
      copy.delete(nextKey);
      return copy;
    });
    setCustomDrafts((prev) => new Map(prev).set(nextKey, chip));
    setChanges((prev) => new Map(prev).set(nextKey, shouldWatch));
    setSelectionOrder((prev) => {
      const cleaned = prev.filter((item) => item !== replacedKey && item !== nextKey);
      return shouldWatch ? [...cleaned, nextKey] : cleaned;
    });
    setVendor(chip.vendor);
    setQuery("");
    setEditingChip(undefined);
    setMode("catalog");
  };

  const handleSelectSuggested = (suggested: InferenceTemplateChip, replacedKey?: string) => {
    const normalized = normalizeCatalogChip(suggested);
    const nextKey = chipKey(normalized);
    if (replacedKey && replacedKey !== nextKey) {
      replaceStagedKey(replacedKey, nextKey);
    }
    if (!detectedKeys.has(nextKey)) {
      setChanges((prev) => new Map(prev).set(nextKey, true));
      setSelectionOrder((prev) => {
        const cleaned = prev.filter((item) => item !== replacedKey && item !== nextKey);
        return [...cleaned, nextKey];
      });
    } else if (replacedKey) {
      setSelectionOrder((prev) => prev.filter((item) => item !== replacedKey));
    }
    setVendor(normalized.vendor);
    setQuery("");
    setEditingChip(undefined);
    setMode("catalog");
  };

  const handleDeleteCustom = (key: string) => {
    setCustomDrafts((prev) => {
      if (!prev.has(key)) return prev;
      const copy = new Map(prev);
      copy.delete(key);
      return copy;
    });
    if (existingCustomByKey.has(key) || existingByKey.has(key)) {
      setRemovedCustomKeys((prev) => new Set(prev).add(key));
    }
    setChanges((prev) => new Map(prev).set(key, false));
    setSelectionOrder((prev) => prev.filter((item) => item !== key));
    setKeyMigrations((prev) => {
      const next: Record<string, string> = {};
      for (const [from, to] of Object.entries(prev)) {
        if (to !== key) next[from] = to;
      }
      return next;
    });
  };

  const handleClearWatched = () => {
    setChanges((current) => {
      const next = new Map(current);
      for (const chip of pending) next.set(chipKey(chip), false);
      return next;
    });
    setSelectionOrder([]);
  };

  const exitCustomMode = () => {
    setMode("catalog");
    setEditingChip(undefined);
  };

  const hasCustomUnsaved = customDrafts.size > 0 || removedCustomKeys.size > 0;
  const handleDismiss = (confirmOnCheckboxOnly = true) => {
    if (mode === "custom") { exitCustomMode(); return; }
    if (changed && (confirmOnCheckboxOnly || hasCustomUnsaved)) {
      confirm({
        title: t("chips.discardTitle"),
        content: t("chips.discardBody"),
        okText: t("editor.discard"),
        okButtonProps: { danger: true },
        cancelText: t("editor.keepEditing"),
        onOk: onClose,
      });
      return;
    }
    onClose();
  };

  return (
    <Dialog
      open
      disablePointerDismissal
      onOpenChange={(open) => {
        if (!open) handleDismiss();
      }}
    >
      <DialogContent
        size="lg"
        className={`faded-disabled max-w-none ${mode === "custom" ? "w-[min(560px,calc(100vw-32px))]" : "w-[min(860px,calc(100vw-32px))]"}`}
      >
        <DialogHeader>
          {mode === "custom" ? (
            <div className="template-custom-dialog-header">
              <Button
                type="button"
                variant="ghost"
                size="sm"
                iconOnly
                aria-label={t("chips.backToCatalog")}
                onClick={exitCustomMode}
              >
                <HugeiconsIcon icon={ArrowLeft02} size={18} strokeWidth={1.8} />
              </Button>
              <DialogTitle>{editingChip ? t("chips.editCustom") : t("chips.addCustom")}</DialogTitle>
            </div>
          ) : (
            <DialogTitle>{t("chips.edit")}</DialogTitle>
          )}
        </DialogHeader>

        {mode === "catalog" ? (
          <>
            <Input
              aria-label={t("chips.search")}
              placeholder={t("chips.search")}
              value={query}
              onChange={(event) => setQuery(event.target.value)}
            />

            <div className="template-chip-picker">
              <nav aria-label={t("columns.vendor")}>
                {vendors.map((item) => {
                  const count = pending.filter((chip) => chip.vendor === item).length;
                  return (
                    <Button
                      key={item}
                      variant="ghost"
                      active={!needle && item === activeVendor}
                      aria-pressed={!needle && item === activeVendor}
                      onClick={() => { setVendor(item); setQuery(""); }}
                      aria-label={vendorName(item, t)}
                    >
                      <VendorLogo vendor={item} size={18} />
                      {count > 0 && <span className="template-chip-vendor-count">{count}</span>}
                    </Button>
                  );
                })}
              </nav>

              <div className="template-chip-options-pane">
                <div className="template-chip-options-bar">
                  <span className="text-label text-fg-muted">
                    {needle ? `${shown.length}` : vendorName(activeVendor, t)}
                  </span>
                  <Button type="button" size="sm" variant="tertiary" onClick={() => openAddCustom(query.trim(), needle ? "" : activeVendor)}>
                    {t("chips.addCustom")}
                  </Button>
                </div>

                <div className="template-chip-options">
                  {groupedShown.map((group) => (
                    <div key={group.title || "__flat__"}>
                      {group.title && <div className="template-chip-arch-heading">{group.title}</div>}
                      {group.items.map((chip) => {
                        const key = chipKey(chip);
                        const locked = detectedKeys.has(key);
                        const isCustom = chip.source === "custom" && !locked && !catalogByKey.has(key);
                        return (
                          <div key={key} className="template-chip-option-row">
                            <label>
                              <Checkbox checked={locked || isSelected(key)} disabled={locked} onCheckedChange={(checked) => setSelected(key, checked)} />
                              <span className="template-chip-option-name">{chipDisplayLabel(chip)}</span>
                              {isCustom && chip.architecture && <span className="template-chip-arch-tag">{chip.architecture}</span>}
                              {locked && <small>{t("chips.detected")}</small>}
                            </label>
                            {isCustom && (
                              <span className="template-chip-option-actions">
                                <Button
                                  type="button"
                                  variant="link"
                                  size="sm"
                                  aria-label={t("chips.editCustomAria", { name: chipDisplayLabel(chip) })}
                                  onClick={() => openEditCustom(chip)}
                                >
                                  {t("flat.edit")}
                                </Button>
                                <Button
                                  type="button"
                                  variant="link"
                                  size="sm"
                                  className="text-fg-danger hover:text-fg-danger"
                                  aria-label={t("chips.deleteCustomAria", { name: chipDisplayLabel(chip) })}
                                  onClick={() => handleDeleteCustom(key)}
                                >
                                  {t("chips.delete")}
                                </Button>
                              </span>
                            )}
                          </div>
                        );
                      })}
                    </div>
                  ))}

                  {!shown.length && (
                    <div className="template-chip-empty">
                      <p className="text-fg-muted">{t("flat.empty")}</p>
                      {query.trim() && (
                        <Button type="button" size="sm" variant="tertiary" onClick={() => openAddCustom(query.trim(), "")}>
                          {t("chips.addCustomNamed", { name: query.trim() })}
                        </Button>
                      )}
                    </div>
                  )}
                </div>
              </div>

              <TemplateChipPickerWatchedPane
                totalCount={pending.length}
                groups={watchedGroups}
                catalogByKey={catalogByKey}
                onClear={handleClearWatched}
                onRemove={(key) => setSelected(key, false)}
              />
            </div>

            <DialogFooter>
              <Button variant="ghost" onClick={() => handleDismiss(false)}>{t("flat.cancel")}</Button>
              <Button
                variant="primary"
                disabled={!changed}
                onClick={() => onApply(
                  pending,
                  Object.keys(keyMigrations).length > 0 ? keyMigrations : undefined,
                  pendingCustomChips,
                )}
              >
                {t("chips.saveSelection")}
              </Button>
            </DialogFooter>
          </>
        ) : (
          <CustomChipForm
            profiles={profiles}
            profilesLoading={profilesLoading}
            profilesError={profilesError}
            onRetryProfiles={() => setProfileAttempt((n) => n + 1)}
            initialVendor={customInitVendor}
            initialName={customInitName}
            editingChip={editingChip}
            onCancel={exitCustomMode}
            onSubmitCustom={handleSubmitCustom}
            onSelectSuggested={handleSelectSuggested}
          />
        )}
      </DialogContent>
    </Dialog>
  );
}
