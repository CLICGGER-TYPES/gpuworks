import { useState } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate } from "react-router-dom";
import { Button } from "./ui/button";
import { DropdownContent, DropdownLabel, DropdownMenu, DropdownSeparator, DropdownTrigger } from "./ui/dropdown";
import { MenuItem } from "./ui/menu-item";
import { ConsoleIcon } from "../ui-kit/consoleIcons";
import { message } from "../ui-kit/feedback";
import { api } from "../api";
import ChangePasswordModal from "./ChangePasswordModal";
import MFAModal from "./mfa/MFAModal";
import DisplayNameModal from "./DisplayNameModal";
import { useSessionUser, useSessionUserUpdate } from "./sessionUser";
import { useAccountMenuItems } from "../extensions/shell";
import { useTenantShown } from "../extensions/featureAccess";
import type { AccountMenuEntry } from "../extensions";

const AccountIcon = ConsoleIcon.account;
const ChevronIcon = ConsoleIcon.chevronDown;

/**
 * UserMenu is the header's account entry: who is signed in, and what they can
 * do with their own account. It calls the user by the display name when there
 * is one and shows the username in the menu, since display names are not
 * unique, and the tenant the session is in, as /auth/me names it, when the
 * console manifest says to name it (tenant_shown): an installation with only
 * the default tenant, which can create no other, names none. Console
 * extensions' account entries follow the built-in ones, before signing out.
 */
export default function UserMenu({ onLogout }: { onLogout: () => void }) {
  const { t } = useTranslation();
  const { t: tAuth } = useTranslation("auth");
  const user = useSessionUser();
  const updateUser = useSessionUserUpdate();
  const [changing, setChanging] = useState(false);
  const [naming, setNaming] = useState(false);
  const [securing, setSecuring] = useState(false);
  const extensionEntries = useAccountMenuItems();
  const tenantShown = useTenantShown();

  const displayName = user?.display_name ?? "";
  const name = displayName || (user?.username ?? t("header.administrator"));
  // The server decides whether this session may name itself.
  const ownEntries = user?.can_set_display_name ? 3 : 2;
  return (
    <>
      <DropdownMenu>
        <DropdownTrigger
          render={(
            <Button variant="ghost" size="md" leadingIcon={AccountIcon} trailingIcon={ChevronIcon} aria-label={t("header.account", { name })}>
              <bdi className="app-header-user app-header-name" title={name}>{name}</bdi>
            </Button>
          )}
        />
        <DropdownContent align="end">
          {user?.tenant && tenantShown && <DropdownLabel>{tAuth("currentTenant", { name: user.tenant.name })}</DropdownLabel>}
          {displayName && user && <DropdownLabel>{tAuth("displayName.username", { username: user.username })}</DropdownLabel>}
          {user?.can_set_display_name && <MenuItem index={0} label={tAuth("displayName.menuItem")} onSelect={() => setNaming(true)} />}
          <MenuItem index={ownEntries - 2} label={t("header.changePassword")} onSelect={() => setChanging(true)} />
          <MenuItem index={ownEntries - 1} label={tAuth("mfa.menuItem")} onSelect={() => setSecuring(true)} />
          {extensionEntries.length > 0 && <ExtensionEntries entries={extensionEntries} firstIndex={ownEntries} />}
          <DropdownSeparator />
          <MenuItem index={ownEntries + extensionEntries.length} label={t("header.logout")} onSelect={onLogout} />
        </DropdownContent>
      </DropdownMenu>
      <DisplayNameModal
        open={naming}
        current={displayName}
        onClose={() => setNaming(false)}
        onSaved={(next) => {
          setNaming(false);
          // An answer for an account that is no longer the signed-in one is not shown.
          if (next.id === user?.id) updateUser(next);
          message.success(tAuth("displayName.done"));
        }}
        onStale={() => {
          const id = user?.id;
          api.me().then((fresh) => { if (fresh.id === id) updateUser(fresh); }).catch(() => {});
        }}
      />
      <MFAModal
        open={securing}
        onClose={() => setSecuring(false)}
        onChanged={() => {
          // The account's second factors changed; read it again where the session caches it.
          const id = user?.id;
          api.me().then((fresh) => { if (fresh.id === id) updateUser(fresh); }).catch(() => {});
        }}
      />
      <ChangePasswordModal
        open={changing}
        policy={user?.password_policy}
        onClose={() => setChanging(false)}
        onChanged={() => {
          setChanging(false);
          message.success(tAuth("changePassword.done"));
          onLogout();
        }}
      />
    </>
  );
}

// ExtensionEntries are the extensions' account entries; each opens its console
// path. Kept apart so the menu needs a router only when an extension adds one.
function ExtensionEntries({ entries, firstIndex }: { entries: readonly AccountMenuEntry[]; firstIndex: number }) {
  const { t } = useTranslation();
  const navigate = useNavigate();
  return (
    <>
      {entries.map((entry, offset) => (
        <MenuItem key={entry.key} index={firstIndex + offset} label={t(entry.labelKey)} onSelect={() => navigate(entry.key)} />
      ))}
    </>
  );
}
