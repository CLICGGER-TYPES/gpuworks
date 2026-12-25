import { useState } from "react";
import { useTranslation } from "react-i18next";
import { Button } from "../../components/ui/button";
import { Dialog, DialogContent, DialogDescription, DialogHeader, DialogTitle } from "../../components/ui/dialog";
import { message } from "../../ui-kit/feedback";
import TemplateRepositoryForm from "../settings/TemplateRepositoryForm";

/** The way back from an offline catalog: an administrator selects the market's source again. */
export function MarketSourceButton() {
  const { t } = useTranslation("inferenceTemplates");
  const { t: settings } = useTranslation("settings");
  const [open, setOpen] = useState(false);
  return <>
    <Button variant="tertiary" onClick={() => setOpen(true)}>{t("market.changeSource")}</Button>
    {open && <Dialog open onOpenChange={setOpen}>
      <DialogContent size="lg" closeButtonLabel={t("online.close")}>
        <DialogHeader>
          <DialogTitle>{t("market.changeSource")}</DialogTitle>
          <DialogDescription>{t("market.changeSourceHint")}</DialogDescription>
        </DialogHeader>
        <TemplateRepositoryForm onSaved={() => { setOpen(false); message.success(settings("repository.saved")); }} />
      </DialogContent>
    </Dialog>}
  </>;
}
