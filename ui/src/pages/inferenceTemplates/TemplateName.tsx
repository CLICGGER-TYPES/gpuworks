import { useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { modelOrganizationColor, modelOrganizationIcon, modelOrganizationKey, modelOrganizationName } from "../inferenceTemplatePresentation";

function initials(value: string) {
  const words = value.split(/[^a-zA-Z0-9]+/).filter(Boolean);
  return (words.length > 1 ? `${words[0][0]}${words[1][0]}` : words[0]?.slice(0, 2) || "AI").toUpperCase();
}

export function OrganizationAvatar({ modelID, size }: { modelID: string; size: number }) {
  const { t } = useTranslation("inferenceTemplates");
  const [failedIcon, setFailedIcon] = useState<string>();
  const icon = modelOrganizationIcon(modelID);
  const organization = modelOrganizationKey(modelID);
  const label = modelOrganizationName(organization, t);
  if (icon && failedIcon !== icon) return <img className="template-organization-logo" width={size} height={size}
    src={icon} alt="" title={label} onError={() => setFailedIcon(icon)} />;
  const color = modelOrganizationColor(organization);
  return <span className="template-organization-fallback" aria-hidden="true" title={label} data-color={color}
    style={{ width: size, height: size, background: color }}>{initials(label)}</span>;
}

export function TemplateName({ modelID, children }: { modelID: string; children: ReactNode }) {
  return <div className="flex w-full min-w-0 items-center gap-2">
    <OrganizationAvatar modelID={modelID} size={28} />
    <div className="min-w-0">
      <div className="truncate">{children}</div>
      <span className="resource-table-sub" title={modelID}>{modelID}</span>
    </div>
  </div>;
}
