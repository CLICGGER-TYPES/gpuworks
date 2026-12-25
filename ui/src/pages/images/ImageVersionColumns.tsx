import { Badge } from "../../components/ui/badge";
import { Button } from "../../components/ui/button";
import { Switch } from "../../components/ui/switch";
import { Tooltip } from "../../components/ui/tooltip";
import { DetailList, DetailListItem, DetailListLabel, DetailListValue } from "../../components/ui/detail-list";
import { formatBytes } from "../../format";
import CopyButton from "../../components/CopyButton";
import type { ResourceColumn } from "../../components/resourceTable/ResourceTable";
import type { ImageCatalogEntry } from "../../api";
import { rollingTag, upstreamGoneTag } from "./ImagePageHelpers";
import type { TFunction } from "i18next";

type Props = {
  seriesEnabled: boolean;
  onSelect: (row: ImageCatalogEntry) => void;
  onToggle?: (row: ImageCatalogEntry, enabled: boolean) => void;
};

// Catalog metadata is read-only here: a system image changes only through a
// manifest, and removing a community or custom version is an action of the
// detail drawer, not of every row.
export function buildVersionColumns({
  seriesEnabled,
  onSelect,
  onToggle,
}: Props, t: TFunction): ResourceColumn<ImageCatalogEntry>[] {
  return [
    {
      title: t("versionTable.column.tag"),
      key: "image_ref",
      dataIndex: "image_ref",
      width: 308,
      // The tag tells a series' versions apart; the repository they share
      // goes under it. The link keeps the full reference as its name.
      render: (value: string, row) => {
        const { repository, tag } = splitImageRef(value);
        return (
          <div className="grid min-w-0 gap-1">
            <div className="flex min-w-0 flex-wrap items-center gap-1">
              <Button asChild variant="link" size="sm" className="h-auto min-h-control-xs max-w-full justify-start px-0 text-left">
                <a
                  href="#image-version"
                  aria-label={value}
                  title={value}
                  onClick={(event) => {
                    event.preventDefault();
                    event.stopPropagation();
                    onSelect(row);
                  }}
                >
                  <code className="whitespace-normal [overflow-wrap:anywhere]">{tag}</code>
                </a>
              </Button>
              {rollingTag(t, row)}
              {upstreamGoneTag(t, row)}
            </div>
            {repository && <span className="truncate text-label text-fg-muted" title={repository}>{repository}</span>}
          </div>
        );
      },
    },
    {
      title: t("versionTable.column.distributed"),
      key: "coverage",
      width: 108,
      render: (_value, row) =>
        `${row.present_nodes ?? 0} / ${row.total_nodes ?? 0}`,
    },
    {
      title: t("versionTable.column.status"),
      key: "enabled",
      width: 176,
      render: (_value, row) =>
        row.deprecated ? (
          <Tooltip
            content={row.deprecated_since ? t("versionTable.deprecatedSince", { version: row.deprecated_since }) : undefined}
          >
            <Badge size="sm" status="warning">
              {row.reference_count
                ? t("versionTable.deprecatedRefs", { refs: row.reference_count })
                : t("versionTable.olderVersion")}
            </Badge>
          </Tooltip>
        ) : !onToggle ? (
          t((row.effective_enabled ?? row.enabled) ? "common.enabled" : "common.disabled")
        ) : (
          <div className="flex flex-wrap items-center gap-1.5" onClick={(event) => event.stopPropagation()}>
            <Switch
              className="p-0"
              labelVisibility="sr-only"
              label={t("versionTable.enabledLabel", { ref: row.image_ref })}
              checked={row.effective_enabled ?? row.enabled}
              disabled={!seriesEnabled}
              title={!seriesEnabled ? t("versionTable.disabledBySeries") : undefined}
              onCheckedChange={(checked) => onToggle(row, checked)}
            />
            {!seriesEnabled && <Badge size="sm" status="neutral">{t("versionTable.disabledBySeries")}</Badge>}
          </div>
        ),
    },
  ];
}

// splitImageRef parts a reference into the repository and what tells its
// versions apart: the tag, or the digest of a pinned reference.
export function splitImageRef(ref: string): { repository: string; tag: string } {
  const at = ref.indexOf("@");
  if (at > 0) return { repository: ref.slice(0, at), tag: ref.slice(at + 1) };
  const colon = ref.lastIndexOf(":");
  if (colon > ref.lastIndexOf("/")) return { repository: ref.slice(0, colon), tag: ref.slice(colon + 1) };
  return { repository: "", tag: ref };
}

// VersionExtra is a version row's expanded detail: runtime metadata beside the
// tag, coverage and state the row keeps.
export function VersionExtra({ row, t }: { row: ImageCatalogEntry; t: TFunction }) {
  const fields = [
    [t("versionTable.column.engineVersion"), row.engine_version || "—"],
    [t("versionTable.column.frameworkVersion"), [row.framework || "—", row.framework_version].filter(Boolean).join(" ")],
    [t("versionTable.column.downloadBytes"), row.download_size_bytes == null ? "—" : formatBytes(row.download_size_bytes)],
    [t("versionTable.column.arch"), row.arch || "multi"],
  ];
  return (
    <DetailList>
      {fields.map(([label, value]) => (
        <DetailListItem key={label}>
          <DetailListLabel>{label}</DetailListLabel><DetailListValue>{value}</DetailListValue>
        </DetailListItem>
      ))}
      <DetailListItem>
        <DetailListLabel>{t("versionTable.column.ref")}</DetailListLabel>
        <DetailListValue className="flex items-center gap-1">
          <code className="min-w-0 whitespace-normal [overflow-wrap:anywhere]">{row.image_ref}</code>
          <CopyButton text={row.image_ref} label={t("versionTable.copyRef")} size="xs" />
        </DetailListValue>
      </DetailListItem>
    </DetailList>
  );
}
