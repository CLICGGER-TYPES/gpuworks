import { useTranslation } from "react-i18next";
import type { DetectedTemplateChip, InferenceTemplateChip } from "../../api";
import { Button } from "../../components/ui/button";
import { ConsoleIcon } from "../../ui-kit/consoleIcons";
import { vendorName } from "../../vendorName";
import { chipDisplayLabel, chipKey } from "../inferenceTemplateFlat";

interface WatchedGroup {
  vendor: string;
  items: DetectedTemplateChip[];
}

export function TemplateChipPickerWatchedPane({
  totalCount,
  groups,
  catalogByKey,
  onClear,
  onRemove,
}: {
  totalCount: number;
  groups: WatchedGroup[];
  catalogByKey: Map<string, InferenceTemplateChip>;
  onClear: () => void;
  onRemove: (key: string) => void;
}) {
  const { t } = useTranslation("inferenceTemplates");

  return (
    <aside className="template-chip-watched-pane" aria-label={t("chips.watchedCount", { count: totalCount })}>
      <div className="template-chip-selection-head">
        <span>{t("chips.watchedCount", { count: totalCount })}</span>
        {totalCount >= 2 && (
          <Button type="button" variant="link" size="sm" onClick={onClear}>
            {t("chips.clearWatched")}
          </Button>
        )}
      </div>
      <div className="template-chip-selection">
        {totalCount === 0 ? (
          <span className="template-chip-watched-empty">{t("chips.emptyWatched")}</span>
        ) : (
          groups.map((group) => (
            <div key={group.vendor} className="template-chip-watched-group">
              <div className="template-chip-watched-vendor">
                {vendorName(group.vendor, t)}
              </div>
              {group.items.map((chip) => {
                const key = chipKey(chip);
                const isCustom = chip.source === "custom" && !catalogByKey.has(key);
                const label = isCustom && chip.architecture ? `${chipDisplayLabel(chip)} · ${chip.architecture}` : chipDisplayLabel(chip);
                return (
                  <div key={key} className="template-chip-watched-item">
                    <span className="template-chip-watched-name" title={label}>{label}</span>
                    <Button
                      type="button"
                      size="xs"
                      variant="ghost"
                      iconOnly
                      aria-label={t("chips.remove", { name: chipDisplayLabel(chip) })}
                      onClick={() => onRemove(key)}
                    >
                      <ConsoleIcon.close size={13} />
                    </Button>
                  </div>
                );
              })}
            </div>
          ))
        )}
      </div>
    </aside>
  );
}
