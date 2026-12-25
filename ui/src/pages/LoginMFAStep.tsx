import { useEffect, useRef, useState } from "react";
import { useForm } from "react-hook-form";
import { useTranslation } from "react-i18next";
import { z } from "zod";
import { zodResolver } from "@hookform/resolvers/zod";
import { Button } from "../components/ui/button";
import { Input } from "../components/ui/input";
import { RadioGroup, RadioItem } from "../components/ui/radio-group";
import { useMFAMethodName } from "../components/mfa/mfaMethodName";
import { FormField } from "../ui-kit/form/FormField";
import { formSubmit } from "../ui-kit/form/submit";
import { Notice } from "../ui-kit/Notice";
import { responseCode, throttledText } from "./loginErrors";

/**
 * What the server answered the right password with when the account has second
 * factors: no session yet, only a ticket the second step trades for one.
 * The password is not kept.
 */
export interface MFAChallenge {
  ticket: string;
  methods: string[];
  username: string;
}

type Values = { code: string };

/**
 * The second sign-in step: a code of one of the account's second-factor
 * methods, sent with the ticket. A wrong code stays here; a ticket the server
 * no longer accepts (expired, used, too many wrong codes) sends the person back
 * to the password with the server's message through onExpired.
 */
export default function LoginMFAStep({ challenge, tenant, onLogin, onBack, onExpired }: {
  challenge: MFAChallenge;
  tenant?: string;
  onLogin: () => void;
  onBack: () => void;
  onExpired: (message: string) => void;
}) {
  const { t } = useTranslation("auth");
  const methodName = useMFAMethodName();
  const schema = z.object({ code: z.string().trim().min(1, t("mfa.codeRequired")) });
  const formRef = useRef<HTMLFormElement>(null);
  const form = useForm<Values>({ resolver: zodResolver(schema), shouldFocusError: false, defaultValues: { code: "" } });
  const [method, setMethod] = useState(challenge.methods[0] ?? "");
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  useEffect(() => { form.setFocus("code"); }, [form]);

  async function submit(values: Values) {
    setLoading(true);
    setError("");
    try {
      const body = { ticket: challenge.ticket, method, code: values.code.trim() };
      const res = await fetch("/api/v1/auth/login/mfa", {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(tenant === undefined ? body : { ...body, tenant }),
      });
      if (res.ok) {
        onLogin();
        return;
      }
      if (res.status === 429) {
        setError(throttledText(t, res));
        return;
      }
      const code = await responseCode(res);
      if (code === "MFA_CHALLENGE_INVALID") {
        onExpired(t("apiError.MFA_CHALLENGE_INVALID", { ns: "common" }));
      } else if (code === "MFA_CODE_INVALID") {
        setError(t("apiError.MFA_CODE_INVALID", { ns: "common" }));
        form.reset({ code: "" });
        form.setFocus("code");
      } else if (code === "MFA_UNAVAILABLE") {
        setError(t("apiError.MFA_UNAVAILABLE", { ns: "common" }));
      } else {
        setError(t("failed"));
      }
    } catch {
      setError(t("failed"));
    } finally {
      setLoading(false);
    }
  }

  return (
    <form ref={formRef} noValidate onSubmit={formSubmit(form, () => formRef.current, submit)} className="flex flex-col gap-4">
      <p className="text-body text-fg-default">{t("mfa.signIn.description", { username: challenge.username })}</p>
      {challenge.methods.length > 1 && (
        <div className="flex flex-col gap-1.5">
          <span id="login-mfa-method" className="px-1.5 text-body font-medium text-fg-muted">{t("mfa.signIn.method")}</span>
          <RadioGroup aria-labelledby="login-mfa-method" value={method} onValueChange={setMethod} className="w-auto flex-row flex-wrap">
            {challenge.methods.map((m, index) => <RadioItem key={m} index={index} value={m} label={methodName(m)} />)}
          </RadioGroup>
        </div>
      )}
      <FormField control={form.control} name="code" required label={t("mfa.code")}>
        {(binding) => (
          <Input {...binding} size="lg" inputMode="numeric" autoComplete="one-time-code" spellCheck={false} disabled={loading}
            onChange={(event) => { binding.onChange(event); setError(""); }} />
        )}
      </FormField>
      {error && <Notice tone="danger" role="alert" title={error} />}
      <Button type="submit" variant="primary" size="lg" className="w-full" loading={loading}>{t("mfa.signIn.submit")}</Button>
      <Button variant="link" size="md" className="w-full" disabled={loading} onClick={onBack}>{t("mfa.signIn.back")}</Button>
    </form>
  );
}
