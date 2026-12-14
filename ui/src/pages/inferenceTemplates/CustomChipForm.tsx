import { useEffect, useMemo, useRef, useState } from "react";
import { useForm } from "react-hook-form";
import { zodResolver } from "@hookform/resolvers/zod";
import { useTranslation } from "react-i18next";
import { z } from "zod";
import {
  api,
  type DetectedTemplateChip,
  type InferenceTemplateChip,
  type TemplateChipResolution,
  type TemplateChipVendorProfile,
} from "../../api";
import { Alert, AlertAction, AlertTitle } from "../../components/ui/alert";
import { Button } from "../../components/ui/button";
import { DialogFooter } from "../../components/ui/dialog";
import { Input } from "../../components/ui/input";
import { HelpTip } from "../../ui-kit/HelpTip";
import { OptionSelect } from "../../ui-kit/OptionSelect";
import { formSubmit } from "../../ui-kit/form/submit";
import { useVendorDictionary } from "../../hooks/useVendorDictionary";
import { compareVendors } from "../../vendors";
import { vendorName } from "../../vendorName";
import { chipDisplayLabel, chipKey, normalizeCatalogChip } from "../inferenceTemplateFlat";

const MANUAL_SENTINEL = "__manual__";
const REQUIRED_CODES = new Set(["VENDOR_REQUIRED", "NAME_REQUIRED", "CC_REQUIRED", "ARCH_ID_REQUIRED"]);

type FormValues = {
  vendor: string;
  name: string;
  presetValue: string;
  manualValue: string;
};

export interface CustomChipFormProps {
  profiles: TemplateChipVendorProfile[];
  profilesLoading?: boolean;
  profilesError?: string;
  onRetryProfiles?: () => void;
  initialVendor?: string;
  initialName?: string;
  editingChip?: DetectedTemplateChip;
  onCancel: () => void;
  onSubmitCustom: (chip: DetectedTemplateChip, replacedKey?: string) => void;
  onSelectSuggested: (chip: InferenceTemplateChip, replacedKey?: string) => void;
}

export function CustomChipForm({
  profiles,
  profilesLoading = false,
  profilesError = "",
  onRetryProfiles,
  initialVendor = "",
  initialName = "",
  editingChip,
  onCancel,
  onSubmitCustom,
  onSelectSuggested,
}: CustomChipFormProps) {
  const { t } = useTranslation("inferenceTemplates");
  const vendorsFromDict = useVendorDictionary();
  const formRef = useRef<HTMLFormElement>(null);
  const mountedRef = useRef(true);
  const submitControllerRef = useRef<AbortController | null>(null);
  useEffect(() => {
    mountedRef.current = true;
    return () => {
      mountedRef.current = false;
      submitControllerRef.current?.abort();
    };
  }, []);

  const initialExtra = useMemo(() => {
    if (!editingChip) return { preset: "", manual: "" };
    const prof = profiles.find((item) => item.vendor === editingChip.vendor);
    if (!prof?.extra_field) return { preset: "", manual: "" };
    const value = prof.extra_field === "cc" ? (editingChip.cc ?? "") : (editingChip.arch_id ?? "");
    if (!value) return { preset: "", manual: "" };
    const matched = (prof.presets ?? []).find((p) => p.value.toLowerCase() === value.toLowerCase());
    return matched ? { preset: matched.value, manual: "" } : { preset: MANUAL_SENTINEL, manual: value };
  }, [editingChip, profiles]);

  const profilesRef = useRef(profiles);
  profilesRef.current = profiles;

  // Presence checks only: format, length, and numeric bounds are owned by
  // GET /api/v1/inference-templates/chips/resolve on the server.
  const schema = useMemo(
    () =>
      z
        .object({
          vendor: z.string().trim().min(1, "VENDOR_REQUIRED"),
          name: z.string().trim().min(1, "NAME_REQUIRED"),
          presetValue: z.string(),
          manualValue: z.string(),
        })
        .superRefine((values, ctx) => {
          const prof = profilesRef.current.find((item) => item.vendor === values.vendor);
          if (!prof?.extra_field || !prof.extra_required) return;
          const isManual = values.presetValue === MANUAL_SENTINEL;
          const extra = isManual ? values.manualValue.trim() : values.presetValue.trim();
          const fieldPath = isManual ? "manualValue" : "presetValue";
          if (!extra) {
            ctx.addIssue({
              code: "custom",
              path: [fieldPath],
              message: prof.extra_field === "cc" ? "CC_REQUIRED" : "ARCH_ID_REQUIRED",
            });
          }
        }),
    [],
  );

  const form = useForm<FormValues>({
    resolver: zodResolver(schema),
    shouldFocusError: false,
    defaultValues: {
      vendor: editingChip?.vendor ?? initialVendor,
      name: editingChip?.name ?? initialName,
      presetValue: initialExtra.preset,
      manualValue: initialExtra.manual,
    },
  });

  const vendor = form.watch("vendor");
  const name = form.watch("name");
  const presetValue = form.watch("presetValue");
  const manualValue = form.watch("manualValue");

  const [resolutionState, setResolutionState] = useState<{ sig: string; data: TemplateChipResolution } | null>(null);
  const [resolving, setResolving] = useState(false);
  const [resolveFailed, setResolveFailed] = useState(false);

  const vendorList = useMemo(() => {
    const ids = new Set<string>([
      ...profiles.map((p) => p.vendor),
      ...vendorsFromDict.map((v) => v.id),
    ]);
    return [...ids].filter(Boolean).sort(compareVendors);
  }, [profiles, vendorsFromDict]);

  const activeProfile = useMemo(
    () => profiles.find((item) => item.vendor === vendor),
    [profiles, vendor],
  );
  const extraFieldKey =
    activeProfile?.extra_field === "cc" ? "cc" : activeProfile?.extra_field === "arch_id" ? "arch_id" : "";
  const effectiveExtra = presetValue === MANUAL_SENTINEL ? manualValue.trim() : presetValue.trim();
  const inputSig = `${vendor}\u0000${name.trim()}\u0000${extraFieldKey}\u0000${effectiveExtra}`;
  const resolution = resolutionState?.sig === inputSig ? resolutionState.data : null;

  const hydratedEditingRef = useRef<string | null>(null);
  const editingKey = editingChip ? chipKey(editingChip) : undefined;

  // Hydrate preset selection once when profiles arrive for an editing chip,
  // without re-injecting the old vendor's CC/arch_id after switching vendors.
  useEffect(() => {
    if (!editingChip || !editingKey || hydratedEditingRef.current === editingKey) return;
    if (vendor !== editingChip.vendor) return;
    if (presetValue || manualValue) {
      hydratedEditingRef.current = editingKey;
      return;
    }
    if (initialExtra.preset) {
      form.setValue("presetValue", initialExtra.preset);
      form.setValue("manualValue", initialExtra.manual);
      hydratedEditingRef.current = editingKey;
    }
  }, [editingChip, editingKey, vendor, initialExtra, presetValue, manualValue, form]);

  // Debounced server-side resolution & catalog-wide match preview.
  useEffect(() => {
    const trimmedName = name.trim();
    setResolveFailed(false);
    if (!trimmedName) {
      setResolutionState(null);
      setResolving(false);
      return;
    }
    let active = true;
    const controller = new AbortController();
    const sig = inputSig;
    const timer = window.setTimeout(() => {
      setResolving(true);
      const cc = extraFieldKey === "cc" ? effectiveExtra : undefined;
      const arch_id = extraFieldKey === "arch_id" ? effectiveExtra : undefined;
      void api
        .resolveInferenceTemplateChip({ vendor: vendor || undefined, name: trimmedName, cc, arch_id }, controller.signal)
        .then(
          (result) => {
            if (!active) return;
            setResolutionState({ sig, data: result });
            setResolving(false);
            // Prefill vendor only from a high-confidence server hint when none is selected yet.
            if (!vendor && result.status === "vendor_required" && result.suggested_vendor) {
              form.setValue("vendor", result.suggested_vendor);
            }
          },
          (reason) => {
            if (!active || (reason as Error).name === "AbortError") return;
            setResolutionState(null);
            setResolveFailed(true);
            setResolving(false);
          },
        );
    }, 200);
    return () => {
      active = false;
      window.clearTimeout(timer);
      controller.abort();
      submitControllerRef.current?.abort();
    };
  }, [vendor, name, effectiveExtra, extraFieldKey, inputSig, form]);

  const serverErrors = resolution?.field_errors ?? {};
  const visibleServerError = (key: string) => {
    const code = serverErrors[key];
    if (!code) return undefined;
    if (REQUIRED_CODES.has(code) && !form.formState.isSubmitted) return undefined;
    return code;
  };

  const vendorErr = form.formState.errors.vendor?.message || visibleServerError("vendor");
  const nameErr = form.formState.errors.name?.message || visibleServerError("name");
  const extraErr =
    form.formState.errors.presetValue?.message ||
    form.formState.errors.manualValue?.message ||
    (extraFieldKey ? visibleServerError(extraFieldKey) : undefined);

  const blockedByResolution =
    profilesLoading ||
    profiles.length === 0 ||
    Boolean(profilesError) ||
    resolving ||
    resolution?.status === "vendor_conflict" ||
    resolution?.status === "catalog_match" ||
    resolution?.status === "detected_duplicate" ||
    Boolean(
      Object.values(serverErrors).some((code) => !REQUIRED_CODES.has(code)),
    );

  const onValid = async (values: FormValues) => {
    if (profilesLoading || profiles.length === 0 || profilesError) return;
    const trimmedName = values.name.trim();
    const extra = values.presetValue === MANUAL_SENTINEL ? values.manualValue.trim() : values.presetValue.trim();
    let currentResolution = resolution;
    if (currentResolution?.status !== "custom_valid") {
      submitControllerRef.current?.abort();
      const controller = new AbortController();
      submitControllerRef.current = controller;
      try {
        setResolving(true);
        setResolveFailed(false);
        const cc = extraFieldKey === "cc" ? extra : undefined;
        const arch_id = extraFieldKey === "arch_id" ? extra : undefined;
        currentResolution = await api.resolveInferenceTemplateChip(
          {
            vendor: values.vendor,
            name: trimmedName,
            cc,
            arch_id,
          },
          controller.signal,
        );
        if (!mountedRef.current || controller.signal.aborted) return;
        setResolutionState({ sig: inputSig, data: currentResolution });
      } catch {
        if (!mountedRef.current || controller.signal.aborted) return;
        setResolveFailed(true);
        return;
      } finally {
        if (mountedRef.current && submitControllerRef.current === controller) {
          setResolving(false);
        }
      }
    }
    if (!mountedRef.current || !currentResolution || currentResolution.status !== "custom_valid" || !currentResolution.chip) return;
    onSubmitCustom({ ...currentResolution.chip, source: "custom" }, editingKey);
  };

  const vendorOptions = vendorList.map((id) => ({
    value: id,
    label: vendorName(id, t),
  }));

  const generationOptions = useMemo(() => {
    if (!activeProfile?.extra_field) return [];
    const items = (activeProfile.presets ?? []).map((preset) => {
      const examples = preset.examples?.length ? ` (${preset.examples.join(" / ")})` : "";
      return { value: preset.value, label: `${preset.architecture}${examples}` };
    });
    if (activeProfile.allow_manual_extra) {
      items.push({
        value: MANUAL_SENTINEL,
        label: activeProfile.extra_field === "cc" ? t("chips.manualCC") : t("chips.manualArchID"),
      });
    }
    return items;
  }, [activeProfile, t]);

  const suggestedDetected = Boolean(resolution?.suggested_detected);

  return (
    <form
      ref={formRef}
      noValidate
      className="template-custom-chip-form"
      onSubmit={formSubmit(form, () => formRef.current, onValid)}
    >
      <div className="template-custom-chip-fields">
        {profilesError && (
          <Alert status="danger">
            <AlertTitle>{t("chips.previewUnavailable")}</AlertTitle>
            {onRetryProfiles && (
              <AlertAction>
                <Button type="button" size="sm" variant="tertiary" onClick={onRetryProfiles}>
                  {t("flat.retry")}
                </Button>
              </AlertAction>
            )}
          </Alert>
        )}
        <div className="template-custom-field" data-form-field="vendor">
          <label className="template-custom-field-label" htmlFor="custom-chip-vendor">
            <span>{t("chips.vendorLabel")}</span>
            <span className="text-fg-danger" aria-hidden="true">*</span>
          </label>
          <OptionSelect
            id="custom-chip-vendor"
            aria-label={t("chips.vendorLabel")}
            aria-invalid={Boolean(vendorErr)}
            aria-describedby={vendorErr ? "custom-chip-vendor-error" : undefined}
            placeholder={t("chips.vendorPlaceholder")}
            value={vendor}
            options={vendorOptions}
            onChange={(next) => {
              form.setValue("vendor", next, { shouldValidate: form.formState.isSubmitted });
              form.setValue("presetValue", "");
              form.setValue("manualValue", "");
            }}
          />
          {vendorErr && (
            <span id="custom-chip-vendor-error" className="text-label text-fg-danger">
              {t(`chips.errors.${vendorErr}`, { defaultValue: vendorErr })}
            </span>
          )}
        </div>

        <div className="template-custom-field" data-form-field="name">
          <label className="template-custom-field-label" htmlFor="custom-chip-name">
            <span>{t("chips.modelLabel")}</span>
            <span className="text-fg-danger" aria-hidden="true">*</span>
          </label>
          <Input
            id="custom-chip-name"
            aria-label={t("chips.modelLabel")}
            aria-invalid={Boolean(nameErr)}
            aria-describedby={nameErr ? "custom-chip-name-error" : undefined}
            placeholder={t("chips.modelPlaceholder")}
            value={name}
            onChange={(event) =>
              form.setValue("name", event.target.value, { shouldValidate: form.formState.isSubmitted })
            }
          />
          {nameErr && (
            <span id="custom-chip-name-error" className="text-label text-fg-danger">
              {t(`chips.errors.${nameErr}`, { defaultValue: nameErr })}
            </span>
          )}
        </div>

        {extraFieldKey && (
          <div className="template-custom-field" data-form-field={presetValue === MANUAL_SENTINEL ? "manualValue" : "presetValue"}>
            <div className="template-custom-field-label">
              <label htmlFor="custom-chip-generation" className="inline-flex items-center gap-1">
                <span>{t("chips.generationLabel")}</span>
                {activeProfile?.extra_required && (
                  <span className="text-fg-danger" aria-hidden="true">*</span>
                )}
              </label>
              <HelpTip content={t("chips.generationHelp")} label={t("chips.generationLabel")} />
            </div>
            <OptionSelect
              id="custom-chip-generation"
              aria-label={t("chips.generationLabel")}
              aria-invalid={Boolean(extraErr && presetValue !== MANUAL_SENTINEL)}
              aria-describedby={extraErr ? "custom-chip-extra-error" : undefined}
              placeholder={t("chips.generationPlaceholder")}
              value={presetValue}
              options={generationOptions}
              onChange={(next) => {
                form.setValue("presetValue", next, { shouldValidate: form.formState.isSubmitted });
                if (next !== MANUAL_SENTINEL) form.setValue("manualValue", "");
              }}
            />
            {presetValue === MANUAL_SENTINEL && (
              <Input
                aria-label={extraFieldKey === "cc" ? t("chips.manualCC") : t("chips.manualArchID")}
                aria-invalid={Boolean(extraErr)}
                aria-describedby={extraErr ? "custom-chip-extra-error" : undefined}
                placeholder={
                  extraFieldKey === "cc" ? t("chips.manualCCPlaceholder") : t("chips.manualArchIDPlaceholder")
                }
                value={manualValue}
                onChange={(event) =>
                  form.setValue("manualValue", event.target.value, { shouldValidate: form.formState.isSubmitted })
                }
              />
            )}
            {extraErr && (
              <span id="custom-chip-extra-error" className="text-label text-fg-danger">
                {t(`chips.errors.${extraErr}`, { defaultValue: extraErr })}
              </span>
            )}
          </div>
        )}

        {resolution?.status === "vendor_conflict" && resolution.suggested_chip && (
          <Alert status="warning">
            <AlertTitle>
              {t("chips.vendorConflict", {
                name: name.trim(),
                vendor: vendorName(resolution.suggested_chip.vendor, t),
                suggested: chipDisplayLabel(normalizeCatalogChip(resolution.suggested_chip)),
              })}
            </AlertTitle>
            {!suggestedDetected && (
              <AlertAction>
                <Button
                  type="button"
                  size="sm"
                  variant="tertiary"
                  onClick={() => onSelectSuggested(resolution.suggested_chip!, editingKey)}
                >
                  {t("chips.switchAndUse", {
                    name: chipDisplayLabel(normalizeCatalogChip(resolution.suggested_chip)),
                  })}
                </Button>
              </AlertAction>
            )}
          </Alert>
        )}

        {resolution?.status === "catalog_match" && resolution.suggested_chip && (
          <Alert status="info">
            <AlertTitle>
              {t("chips.catalogMatch", {
                name: chipDisplayLabel(normalizeCatalogChip(resolution.suggested_chip)),
                models: resolution.match_preview?.models ?? 0,
                specs: resolution.match_preview?.deployable ?? 0,
              })}
            </AlertTitle>
            <AlertAction>
              <Button
                type="button"
                size="sm"
                variant="tertiary"
                onClick={() => onSelectSuggested(resolution.suggested_chip!, editingKey)}
              >
                {t("chips.useCatalog")}
              </Button>
            </AlertAction>
          </Alert>
        )}

        {(resolution?.status === "detected_duplicate" ||
          (resolution?.status === "vendor_conflict" && suggestedDetected)) && (
          <Alert status="info">
            <AlertTitle>{t("chips.detectedDuplicate")}</AlertTitle>
          </Alert>
        )}

        {resolution?.status === "custom_valid" && resolution.match_preview && (
          <Alert status={resolution.match_preview.models > 0 ? "info" : "neutral"}>
            <AlertTitle>
              {resolution.match_preview.models > 0
                ? t("chips.previewMatched", {
                    models: resolution.match_preview.models,
                    specs: resolution.match_preview.deployable,
                  })
                : t("chips.previewEmpty")}
            </AlertTitle>
          </Alert>
        )}

        {resolveFailed && name.trim() && vendor && (!activeProfile?.extra_required || effectiveExtra) && (
          <Alert status="warning">
            <AlertTitle>{t("chips.previewUnavailable")}</AlertTitle>
          </Alert>
        )}
      </div>

      <DialogFooter>
        <Button type="button" variant="ghost" onClick={onCancel}>
          {t("flat.cancel")}
        </Button>
        <Button type="submit" variant="primary" disabled={blockedByResolution}>
          {editingChip ? t("chips.updateCustom") : t("chips.addToWatched")}
        </Button>
      </DialogFooter>
    </form>
  );
}
