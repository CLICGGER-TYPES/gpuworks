import { useRef, useState, type ReactNode } from "react";
import { useForm } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { z } from "zod";
import { zodResolver } from "@hookform/resolvers/zod";
import { Button } from "../ui/button";
import { Input } from "../ui/input";
import { FormField } from "../../ui-kit/form/FormField";
import { formSubmit } from "../../ui-kit/form/submit";
import { Notice } from "../../ui-kit/Notice";
import { PasswordInput } from "../../ui-kit/PasswordInput";
import { APIError, apiErrorText } from "../../apiError";

type Values = { code: string; password: string };
const EMPTY: Values = { code: "", password: "" };
const FIELD_ERRORS: Record<string, keyof Values> = { MFA_CODE_INVALID: "code", CURRENT_PASSWORD_INVALID: "password" };

/**
 * MFAProofForm asks for a code and the current password, the proof both
 * turning a method on and turning it off need. The server judges both: a
 * wrong code or password lands on its field, any other refusal above the form,
 * where errorAction may offer what to do about it.
 */
export default function MFAProofForm({ submitLabel, onSubmit, onCancel, errorAction, children }: {
  submitLabel: string;
  onSubmit: (code: string, password: string) => Promise<void>;
  onCancel: () => void;
  errorAction?: (error: APIError) => ReactNode;
  children?: ReactNode;
}) {
  const { t } = useTranslation("auth");
  const { t: tCommon } = useTranslation("common");
  const schema = z.object({
    code: z.string().trim().min(1, t("mfa.codeRequired")),
    password: z.string().min(1, t("mfa.currentPasswordRequired")),
  });
  const formRef = useRef<HTMLFormElement>(null);
  const form = useForm<Values>({ resolver: zodResolver(schema), shouldFocusError: false, defaultValues: EMPTY });
  const [saving, setSaving] = useState(false);
  const [failure, setFailure] = useState<{ text: string; action?: ReactNode } | null>(null);

  async function submit(values: Values) {
    setSaving(true);
    setFailure(null);
    try {
      await onSubmit(values.code.trim(), values.password);
    } catch (err) {
      const field = err instanceof APIError ? FIELD_ERRORS[err.code] : undefined;
      if (field && err instanceof APIError) form.setError(field, { message: apiErrorText(tCommon, err) });
      else setFailure({ text: apiErrorText(tCommon, err), action: err instanceof APIError ? errorAction?.(err) : undefined });
    } finally {
      setSaving(false);
    }
  }

  return (
    <form ref={formRef} noValidate onSubmit={formSubmit(form, () => formRef.current, submit)} className="flex flex-col gap-4">
      {failure && <Notice tone="danger" title={failure.text} action={failure.action} />}
      {children}
      <FormField control={form.control} name="code" required label={t("mfa.code")}>
        {(binding) => <Input {...binding} inputMode="numeric" autoComplete="one-time-code" spellCheck={false} disabled={saving} />}
      </FormField>
      <FormField control={form.control} name="password" required label={t("mfa.currentPassword")}>
        {(binding) => <PasswordInput {...binding} autoComplete="current-password" disabled={saving} />}
      </FormField>
      <div className="flex justify-end gap-2">
        <Button variant="ghost" onClick={onCancel} disabled={saving}>{tCommon("actions.cancel")}</Button>
        <Button type="submit" variant="primary" loading={saving}>{submitLabel}</Button>
      </div>
    </form>
  );
}
