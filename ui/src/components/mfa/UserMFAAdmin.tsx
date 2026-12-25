import { useTranslation } from "react-i18next";
import { Badge } from "../ui/badge";
import { Button } from "../ui/button";
import { confirm, message } from "../../ui-kit/feedback";
import { api, type ManagedUser } from "../../api";
import { apiErrorText } from "../../apiError";
import { useMFAMethodName } from "./mfaMethodName";

/** The two-factor methods an account has, as one tag; nothing when it has none. */
export function UserMFATag({ methods }: { methods: readonly string[] }) {
  const { t } = useTranslation("auth");
  const methodName = useMFAMethodName();
  if (methods.length === 0) return null;
  return <Badge>{t("mfa.admin.tag", { methods: methods.map(methodName).join(", ") })}</Badge>;
}

/**
 * The administrator's "reset two-factor" action for one account. The server
 * says whether it applies (actions.can_reset_mfa); without it nothing is
 * shown. A refusal, such as resetting one's own, appears in the confirmation.
 */
export function ResetUserMFAAction({ user, onReset }: { user: Pick<ManagedUser, "id" | "username" | "actions">; onReset: (user: ManagedUser) => void }) {
  const { t } = useTranslation("auth");
  const { t: tCommon } = useTranslation("common");
  if (!user.actions.can_reset_mfa) return null;
  const ask = () => confirm({
    title: t("mfa.admin.resetTitle", { username: user.username }),
    content: <p className="text-body text-fg-muted">{t("mfa.admin.resetBody")}</p>,
    okText: t("mfa.admin.resetConfirm"),
    okButtonProps: { danger: true },
    onOk: async () => {
      let updated: ManagedUser;
      try {
        updated = await api.resetUserMFA(user.id);
      } catch (err) {
        // The confirmation shows the message of what it was refused with, in the reader's language.
        throw new Error(apiErrorText(tCommon, err));
      }
      message.success(t("mfa.admin.resetDone", { username: user.username }));
      onReset(updated);
    },
  });
  return <Button variant="secondary" size="sm" onClick={ask}>{t("mfa.admin.reset")}</Button>;
}
