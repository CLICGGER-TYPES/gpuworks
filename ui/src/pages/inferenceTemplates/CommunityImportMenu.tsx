import { useEffect, useRef, useState } from "react";
import { useTranslation } from "react-i18next";
import { useNavigate } from "react-router-dom";
import { api } from "../../api";
import { APIError } from "../../apiError";
import { Button } from "../../components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "../../components/ui/dialog";
import { DropdownContent, DropdownMenu, DropdownTrigger } from "../../components/ui/dropdown";
import { Field, FieldError, FieldLabel } from "../../components/ui/field";
import { MenuItem } from "../../components/ui/menu-item";
import { Textarea } from "../../components/ui/textarea";
import { ConsoleIcon } from "../../ui-kit/consoleIcons";
import { releaseQuery } from "./communityLinks";

export function CommunityImportMenu({ allowLinks = true }: { allowLinks?: boolean }) {
  const { t } = useTranslation("inferenceTemplates");
  const navigate = useNavigate();
  const [open, setOpen] = useState(false);
  if (!allowLinks) return <Button variant="primary" leadingIcon={ConsoleIcon.add} onClick={() => navigate("/community/import")}>{t("views.file")}</Button>;
  return <>
    <DropdownMenu>
      <DropdownTrigger render={<Button variant="primary" leadingIcon={ConsoleIcon.add} trailingIcon={ConsoleIcon.chevronDown}>{t("flat.importTemplates")}</Button>} />
      <DropdownContent align="end">
        <MenuItem index={0} label={t("importLink.title")} onSelect={() => setOpen(true)} />
        <MenuItem index={1} label={t("views.file")} onSelect={() => navigate("/community/import")} />
      </DropdownContent>
    </DropdownMenu>
    {open && <LinkDialog onClose={() => setOpen(false)} />}
  </>;
}

export function LinkDialog({ onClose }: { onClose: () => void }) {
  const { t } = useTranslation("inferenceTemplates");
  const navigate = useNavigate();
  const [link, setLink] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);
  const pending = useRef<AbortController | null>(null);
  useEffect(() => () => pending.current?.abort(), []);

  function resetRequest() {
    pending.current?.abort();
    pending.current = null;
    setBusy(false);
    setError("");
  }

  function close() {
    resetRequest();
    onClose();
  }

  async function review() {
    if (!link.trim() || pending.current) return;
    const request = new AbortController();
    pending.current = request;
    setBusy(true);
    setError("");
    try {
      const release = await api.community.resolveLink({ link }, request.signal);
      if (request.signal.aborted) return;
      // The same locator as a marketplace handoff. Never put the pasted URL in history.
      const query = releaseQuery(release);
      close();
      navigate("/community/import?" + query);
    } catch (reason) {
      if (request.signal.aborted) return;
      pending.current = null;
      setBusy(false);
      const code = reason instanceof APIError ? reason.code : "";
      switch (code) {
        case "COMMUNITY_LINK_INVALID": setError(t("common:apiError.COMMUNITY_LINK_INVALID")); break;
        case "COMMUNITY_UNTRUSTED": setError(t("importLink.untrusted")); break;
        case "COMMUNITY_OFFLINE": setError(t("common:apiError.COMMUNITY_OFFLINE")); break;
        case "AUTHENTICATION_REQUIRED": setError(t("common:apiError.AUTHENTICATION_REQUIRED")); break;
        case "ACTION_NOT_ALLOWED": setError(t("importLink.denied")); break;
        default: setError(t("importLink.failed"));
      }
    }
  }

  return <Dialog open onOpenChange={open => { if (!open) close(); }}>
    <DialogContent size="lg" closeButtonLabel={t("online.close")}>
      <DialogHeader>
        <DialogTitle>{t("importLink.title")}</DialogTitle>
        <DialogDescription>{t("importLink.hint")}</DialogDescription>
      </DialogHeader>
      <Field invalid={!!error}>
        <FieldLabel>{t("importLink.label")}</FieldLabel>
        <Textarea autoFocus rows={3} dir="ltr" inputMode="url" autoComplete="off" autoCapitalize="none" spellCheck={false}
          placeholder={t("importLink.placeholder")} value={link}
          onChange={event => { resetRequest(); setLink(event.target.value); }}
          onKeyDown={event => {
            if (event.key === "Enter" && !event.nativeEvent.isComposing) {
              event.preventDefault();
              void review();
            }
          }} />
        {error && <FieldError role="alert" match>{error}</FieldError>}
      </Field>
      <DialogFooter className="flex-wrap">
        {error && <Button variant="tertiary" className="mr-auto" onClick={() => { close(); navigate("/community/import"); }}>{t("views.file")}</Button>}
        <Button variant="secondary" onClick={close}>{t("flat.cancel")}</Button>
        <Button variant="primary" disabled={!link.trim()} loading={busy} onClick={() => void review()}>{t("importLink.review")}</Button>
      </DialogFooter>
    </DialogContent>
  </Dialog>;
}
