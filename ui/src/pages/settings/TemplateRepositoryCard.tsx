import { useTranslation } from "react-i18next";
import SettingsSection from "./SettingsSection";
import TemplateRepositoryForm from "./TemplateRepositoryForm";

export default function TemplateRepositoryCard() {
  const { t } = useTranslation("settings");
  return <SettingsSection id="template-repository" title={t("repository.title")} headingId="template-repository-title">
    <TemplateRepositoryForm />
  </SettingsSection>;
}
