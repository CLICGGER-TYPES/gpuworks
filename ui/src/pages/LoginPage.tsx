import { CloudServerOutlined, LockOutlined, UserOutlined } from "@ant-design/icons";
import { Alert, Button, Form, Input, Typography } from "antd";
import { useEffect, useState } from "react";
import { useTranslation } from "react-i18next";
import { api } from "../api";
import { APIError, apiErrorText, productMessageText } from "../apiError";
import type { SignInOptions } from "../api";
import LanguageSwitcher from "../components/LanguageSwitcher";
import ForgotPasswordHint from "../components/ForgotPasswordHint";
import { BrandMark, useBranding, useDocumentBranding } from "../branding";
import { Button as ZButton } from "../components/ui/button";
import LoginMFAStep, { type MFAChallenge } from "./LoginMFAStep";
import { throttledText } from "./loginErrors";

const { Title } = Typography;

/**
 * The slug of the tenant whose sign-in page this is, from /t/<slug>/login;
 * undefined on /login and every other address, which sign in to the
 * default tenant. Which tenant has the slug is the server's to say.
 */
export function signInPageTenant(pathname: string = window.location.pathname): string | undefined {
  const match = /^\/t\/([^/]+)\/login\/?$/.exec(pathname);
  if (!match) return undefined;
  try {
    return decodeURIComponent(match[1]);
  } catch {
    return match[1];
  }
}

export default function LoginPage({ onLogin }: { onLogin: () => void }) {
  const { t } = useTranslation("auth");
  // The page is its address: going to another tenant's page renders it again.
  const [, setAddress] = useState(window.location.pathname);
  const branding = useBranding();
  useDocumentBranding(branding);
  // Start the server's update check while the administrator signs in; the
  // header reads the result afterwards. Nothing here depends on it.
  useEffect(() => {
    api.prefetchUpdates().catch(() => {});
  }, []);

  return (
    <main className="auth-page">
      <div className="auth-language-switcher"><LanguageSwitcher /></div>
      <div className="auth-shell">
        <section className="auth-brand-panel" aria-label={t("productInfo", { product: branding.productName })}>
          <div className="auth-brand-content">
            <BrandMark logo={branding.logo} label={branding.productName} />
            {/* The built-in wordmark already spells the default name. */}
            {branding.productNameSet && <div className="auth-brand-name">{branding.productName}</div>}
            <div className="auth-brand-copy">{branding.loginDescription}</div>
          </div>
        </section>

        <section className="auth-form-panel">
          <CloudServerOutlined style={{ color: "#005bd4", fontSize: 24, marginBottom: 16 }} aria-hidden="true" />
          <Title level={2} className="auth-title">{t("title")}</Title>
          <SignInMethods
            onLogin={onLogin}
            tenant={signInPageTenant()}
            onReturn={(path) => { window.history.replaceState(window.history.state, "", path); setAddress(path); }}
          />
        </section>
      </div>
    </main>
  );
}

/**
 * The password form and the identity sources the server offers, as
 * GET /api/v1/auth/sign-in-options says. Until it answers, or if it fails,
 * the password form alone is shown: the server decides who may use it. A
 * failed read says so and can be retried, since the entries it would list
 * may be the only way in for most people. On a tenant's page (tenant is its
 * slug) the server names the tenant, or answers that no tenant has the
 * slug, and then the page offers no form, only the default tenant's page.
 * When a refused sign-in began on a tenant's page but left the browser on
 * /login, the server says which page (return_path); onReturn goes there, and
 * that page shows the refusal.
 */
function SignInMethods({ onLogin, tenant, onReturn }: { onLogin: () => void; tenant?: string; onReturn: (path: string) => void }) {
  const { t } = useTranslation("auth");
  const { t: tCommon } = useTranslation("common");
  const [options, setOptions] = useState<SignInOptions | null>(null);
  const [failed, setFailed] = useState(false);
  const [missing, setMissing] = useState<APIError | null>(null);
  const [attempt, setAttempt] = useState(0);
  const [showPassword, setShowPassword] = useState(false);
  useEffect(() => {
    let alive = true;
    setFailed(false);
    setMissing(null);
    api.signInOptions(tenant)
      .then((o) => {
        if (!alive) return;
        // Only a tenant's sign-in page of this console is followed.
        if (o.return_path && tenant === undefined && signInPageTenant(o.return_path) !== undefined) onReturn(o.return_path);
        else setOptions(o);
      })
      .catch((err: unknown) => {
        if (!alive) return;
        // Only the server's word that the page's tenant does not exist
        // takes the form away; any other failure keeps it, with a retry.
        if (tenant !== undefined && err instanceof APIError && err.code === "TENANT_NOT_FOUND") setMissing(err);
        else setFailed(true);
      });
    return () => { alive = false; };
  }, [attempt, tenant]);

  const defaultTenantLink = (
    <ZButton asChild variant="tertiary" size="lg" className="w-full"><a href="/login">{t("defaultTenantSignIn")}</a></ZButton>
  );
  if (missing) return (
    <>
      <p role="alert" className="mb-3 text-body text-fg-danger">{apiErrorText(tCommon, missing)}</p>
      {defaultTenantLink}
    </>
  );

  const entries = options?.entries ?? [];
  // The refusal of this browser's last sign-in through an identity source,
  // as the server reads it from its cookie; the address bar plays no part.
  const refusal = options?.refusal;
  // The server folds the form when only local administrators use a password;
  // it stays one click away, since they must always be able to sign in.
  const passwordFolded = options?.password_form === "folded" && !showPassword;
  // On a tenant's page where no account has a use for a password, the server
  // hides the form altogether.
  const passwordOffered = !passwordFolded && options?.password_form !== "hidden";
  // With no source to sign in through either, the page has no way in: it leads
  // to the default tenant's, where the local administrators sign in.
  const noWayIn = options?.password_form === "hidden" && entries.length === 0;
  return (
    <>
      {options?.tenant && <p className="mb-3 text-body text-fg-default">{t("currentTenant", { name: options.tenant.name })}</p>}
      {failed && (
        <div role="alert" className="mb-3 flex items-center justify-between gap-2 text-body text-fg-danger">
          <span>{t("signInOptionsFailed")}</span>
          <ZButton variant="tertiary" size="sm" onClick={() => setAttempt((n) => n + 1)}>{t("retry")}</ZButton>
        </div>
      )}
      {refusal && <p role="alert" className="mb-3 text-body text-fg-danger">{productMessageText(tCommon, refusal)}</p>}
      {options?.notice && <p role="status" className="mb-3 text-body text-fg-muted">{productMessageText(tCommon, options.notice)}</p>}
      {noWayIn && defaultTenantLink}
      {passwordOffered && <LoginForm onLogin={onLogin} tenant={tenant} />}
      {entries.length > 0 && (
        <nav aria-label={t("signInWithOthers")} className="mt-4 flex flex-col gap-2">
          {passwordOffered && <p className="text-label text-fg-muted text-center">{t("signInWithOthers")}</p>}
          {entries.map((e) => (
            <ZButton key={e.source} asChild variant="tertiary" size="lg">
              <a href={e.url}>{e.label}</a>
            </ZButton>
          ))}
        </nav>
      )}
      {passwordFolded && (
        <ZButton variant="link" size="md" className="mt-3 w-full" onClick={() => setShowPassword(true)}>{t("localAdminSignIn")}</ZButton>
      )}
    </>
  );
}

/**
 * The sign-in form; tenant is the slug of the account's tenant, sent with the
 * sign-in, none for the default tenant. An account with second factors does not
 * get a session from its password: the server answers with a ticket and the
 * form asks for a code (LoginMFAStep). Only the ticket is kept, not the password.
 */
export function LoginForm({ onLogin, tenant }: { onLogin: () => void; tenant?: string }) {
  const [challenge, setChallenge] = useState<MFAChallenge | null>(null);
  // The username the password step starts with, and why the person is back on it.
  const [username, setUsername] = useState("");
  const [notice, setNotice] = useState("");

  if (challenge) {
    return (
      <LoginMFAStep
        challenge={challenge}
        tenant={tenant}
        onLogin={onLogin}
        onBack={() => { setChallenge(null); setNotice(""); }}
        onExpired={(message) => { setChallenge(null); setNotice(message); }}
      />
    );
  }
  return (
    <PasswordStep
      tenant={tenant}
      username={username}
      notice={notice}
      onLogin={onLogin}
      onChallenge={(next) => { setUsername(next.username); setNotice(""); setChallenge(next); }}
    />
  );
}

function PasswordStep({ tenant, username, notice, onLogin, onChallenge }: {
  tenant?: string;
  username: string;
  notice: string;
  onLogin: () => void;
  onChallenge: (challenge: MFAChallenge) => void;
}) {
  const { t } = useTranslation("auth");
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState(notice);
  const [form] = Form.useForm<{ username: string; password: string }>();

  async function submit(values: { username: string; password: string }) {
    setLoading(true);
    setError("");
    try {
      const res = await fetch("/api/v1/auth/login", {
        method: "POST",
        credentials: "include",
        headers: { "Content-Type": "application/json" },
        body: JSON.stringify(tenant === undefined ? values : { ...values, tenant }),
      });
      if (res.status === 429) {
        setError(throttledText(t, res));
        return;
      }
      if (!res.ok) {
        setError(t(res.status === 401 ? "invalidCredentials" : "failed"));
        return;
      }
      const next = await mfaChallenge(res, values.username);
      if (next) onChallenge(next);
      else onLogin();
    } catch {
      setError(t("failed"));
    } finally {
      setLoading(false);
    }
  }

  return (
    <Form form={form} layout="vertical" onFinish={submit} requiredMark={false} initialValues={{ username }}>
      <Form.Item label={t("username")} name="username" rules={[{ required: true, whitespace: true, message: t("usernameRequired") }]}>
        <Input size="large" prefix={<UserOutlined />} placeholder={t("username")} autoComplete="username" onChange={() => error && setError("")} />
      </Form.Item>
      <Form.Item label={t("password")} name="password" rules={[{ required: true, whitespace: true, message: t("passwordRequired") }]}>
        <Input.Password size="large" prefix={<LockOutlined />} placeholder={t("password")} autoComplete="current-password" onChange={() => error && setError("")} />
      </Form.Item>
      <div className="auth-error-slot">
        {error && <Alert type="error" showIcon message={error} role="alert" />}
      </div>
      <Button className="auth-submit" type="primary" htmlType="submit" loading={loading}>
        {t("submit")}
      </Button>
      <ForgotPasswordHint />
    </Form>
  );
}

/** The ticket of a 200 sign-in answer that asks for a second factor (next_step "mfa"); null for a signed-in answer. */
async function mfaChallenge(res: Response, username: string): Promise<MFAChallenge | null> {
  let body: { next_step?: unknown; ticket?: unknown; methods?: unknown };
  try {
    body = await res.json();
  } catch {
    return null;
  }
  if (body?.next_step !== "mfa" || typeof body.ticket !== "string") return null;
  const methods = Array.isArray(body.methods) ? body.methods.filter((m): m is string => typeof m === "string") : [];
  return { ticket: body.ticket, methods, username };
}
