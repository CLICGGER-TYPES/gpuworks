import { useTranslation } from "react-i18next";
import PullProxies from "./PullProxies";
import PullSourceRules from "./PullSourceRules";
import Credentials from "./Credentials";
import SyncGroups from "./SyncGroups";
import SettingsSection from "../SettingsSection";

/**
 * The pull settings say how nodes get images and models. Each kind is one
 * block of the settings page: "Online pulls" holds the source rules, the
 * proxies nodes go out through and the credentials for private registries and
 * model sites; "Sync between nodes" holds the sync groups (shared by images
 * and models). A deployment carries no source of its own; every node reads
 * these when it pulls (ADR 0048).
 */
export function PullRulesSection() {
  const { t } = useTranslation("settings");
  return <SettingsSection id="pull-rules" title={t("pull.tabs.rules")}><PullSourceRules /></SettingsSection>;
}

export function PullProxiesSection() {
  const { t } = useTranslation("settings");
  return <SettingsSection id="pull-proxies" title={t("pull.tabs.proxies")}><PullProxies /></SettingsSection>;
}

export function PullCredentialsSection() {
  const { t } = useTranslation("settings");
  return <SettingsSection id="pull-credentials" title={t("pull.tabs.credentials")}><Credentials /></SettingsSection>;
}

export function SyncGroupsSection() {
  const { t } = useTranslation("settings");
  return <SettingsSection id="sync-groups" title={t("pull.tabs.groups")}><SyncGroups /></SettingsSection>;
}
