import { useState } from "react";
import { useTranslation } from "react-i18next";
import { Badge } from "../../components/ui/badge";
import { Button } from "../../components/ui/button";

// At most this many scope badges are shown inline inside an expanded row
// before folding the rest behind an explicit expand toggle, keeping large
// collections compact.
const SCOPE_PREVIEW_LIMIT = 6;

export function DiagnosticsBundleScopeNotice({ label }: { label: string }) {
  return (
    <div className="mb-2">
      <Badge size="sm" color="orange">{label}</Badge>
    </div>
  );
}

export function ScopeTagList({ label, names }: { label: string; names: string[] }) {
  const { t } = useTranslation("settings");
  const [expanded, setExpanded] = useState(false);
  if (names.length === 0) return null;
  const hidden = names.length > SCOPE_PREVIEW_LIMIT && !expanded ? names.length - SCOPE_PREVIEW_LIMIT : 0;
  const visible = hidden > 0 ? names.slice(0, SCOPE_PREVIEW_LIMIT) : names;
  return (
    <div className="mb-1.5 flex flex-wrap items-start gap-2">
      <span className="whitespace-nowrap text-caption leading-[22px] text-fg-muted">
        {label}:
      </span>
      <div
        className={`flex min-w-0 flex-1 flex-wrap items-center gap-1${expanded ? " max-h-36 overflow-y-auto" : ""}`}
      >
        {visible.map((name, idx) => (
          <Badge key={`${name}-${idx}`} size="sm" status="neutral" className="bg-bg-surface">{name}</Badge>
        ))}
        {hidden > 0 && (
          <Button size="xs" variant="tertiary" onClick={() => setExpanded(true)}>
            {t("diagnostics.bundle.scopeShowMore", { count: hidden })}
          </Button>
        )}
        {expanded && names.length > SCOPE_PREVIEW_LIMIT && (
          <Button size="xs" variant="tertiary" onClick={() => setExpanded(false)}>
            {t("diagnostics.bundle.scopeShowLess")}
          </Button>
        )}
      </div>
    </div>
  );
}
