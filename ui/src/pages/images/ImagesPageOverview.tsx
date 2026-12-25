import { useRef } from "react";
import { useTranslation } from "react-i18next";
import type { ImageSeries } from "../../api";
import PageHeader from "../../components/PageHeader";
import { Button } from "../../components/ui/button";
import { Tabs, TabsList, TabItem } from "../../components/ui/tabs";
import { ConsoleIcon } from "../../ui-kit/consoleIcons";
import { Notice } from "../../ui-kit/Notice";
import ImageSeriesTable from "./ImageSeriesTable";
import ImageSummaryCards from "./ImageSummaryCards";

export type ImageSourceTab = "official" | "community" | "custom";

type Props = {
  canManage: boolean;
  sourceTab: ImageSourceTab;
  onSourceTabChange: (tab: ImageSourceTab) => void;
  series: ImageSeries[];
  loading: boolean;
  error?: Error | null;
  updatedAt?: Date | null;
  /** The catalog version the last check or upload in this session brought in. */
  catalogVersion: string;
  syncingCatalog: boolean;
  onSyncCatalog: () => void;
  uploadingManifest: boolean;
  onUploadManifest: (file: File) => void;
  onOpenImport: () => void;
  seriesCount?: number;
  totalVersions?: number;
  distributed?: number;
  sourceError: string | null;
  onDismissSourceError: () => void;
  onRefresh: () => void;
  onOpenSeries: (row: ImageSeries) => void;
  onToggleSeries: (row: ImageSeries, enabled: boolean) => void;
  onDeleteSeries: (row: ImageSeries) => void;
};

export default function ImagesPageOverview({
  canManage,
  sourceTab,
  onSourceTabChange,
  series,
  loading,
  error,
  updatedAt,
  catalogVersion,
  syncingCatalog,
  onSyncCatalog,
  uploadingManifest,
  onUploadManifest,
  onOpenImport,
  seriesCount,
  totalVersions,
  distributed,
  sourceError,
  onDismissSourceError,
  onRefresh,
  onOpenSeries,
  onToggleSeries,
  onDeleteSeries,
}: Props) {
  const { t } = useTranslation("images");
  const { t: tc } = useTranslation("common");
  const manifestInputRef = useRef<HTMLInputElement>(null);

  return (
    <>
      <PageHeader
        title={t("page.title")}
        description={t("page.description")}
        extra={
          <Button
            variant="secondary"
            leadingIcon={ConsoleIcon.refresh}
            loading={loading}
            onClick={onRefresh}
          >
            {t("page.refresh")}
          </Button>
        }
      />
      <div className="repository-tab-row image-tab-row">
        <Tabs
          variant="underline"
          value={sourceTab}
          onValueChange={(key) => onSourceTabChange(key as ImageSourceTab)}
        >
          <TabsList aria-label={t("page.tabList")}>
            {(["official", "community", "custom"] as const).map((key) => (
              <TabItem key={key} value={key} label={t(`page.tab.${key}`)} />
            ))}
          </TabsList>
        </Tabs>
        <ImageSummaryCards
          seriesCount={seriesCount}
          totalVersions={totalVersions}
          distributed={distributed}
        />
      </div>
      {canManage && sourceTab === "official" && (
        <div className="mb-3 flex flex-wrap items-center gap-2">
          <Button
            variant="primary"
            loading={syncingCatalog}
            disabled={uploadingManifest}
            onClick={onSyncCatalog}
          >
            {t("page.catalog.update")}
          </Button>
          <input
            ref={manifestInputRef}
            type="file"
            accept=".json,application/json"
            className="sr-only"
            tabIndex={-1}
            aria-hidden="true"
            disabled={syncingCatalog || uploadingManifest}
            onChange={(event) => {
              const file = event.target.files?.[0];
              if (file) onUploadManifest(file);
              event.target.value = "";
            }}
          />
          <Button
            variant="secondary"
            leadingIcon={ConsoleIcon.upload}
            loading={uploadingManifest}
            disabled={syncingCatalog}
            onClick={() => manifestInputRef.current?.click()}
          >
            {t("page.catalog.upload")}
          </Button>
          <span className="text-label text-fg-muted">
            {catalogVersion ? t("page.catalog.version", { version: catalogVersion }) : t("page.catalog.hint")}
          </span>
        </div>
      )}
      {canManage && sourceTab !== "official" && (
        <div className="mb-3 flex items-center">
          <Button variant="primary" leadingIcon={ConsoleIcon.add} onClick={onOpenImport}>
            {t(sourceTab === "community" ? "page.addCommunity" : "page.addCustom")}
          </Button>
        </div>
      )}
      {sourceError && (
        <Notice
          tone="warning"
          className="mb-4"
          title={t("page.operationNotice")}
          action={
            <Button
              variant="ghost"
              size="sm"
              iconOnly
              aria-label={tc("actions.close")}
              onClick={onDismissSourceError}
            >
              <ConsoleIcon.close />
            </Button>
          }
        >
          {sourceError}
        </Notice>
      )}
      {error && (
        <Notice
          tone="danger"
          className="mb-4"
          title={t("page.loadFailed")}
          action={
            <Button variant="secondary" size="sm" onClick={onRefresh}>
              {t("common.retry")}
            </Button>
          }
        >
          {error.message}
        </Notice>
      )}
      {/* Each source tab starts with its own search and filters. */}
      <ImageSeriesTable
        key={sourceTab}
        rows={series}
        loading={loading}
        updatedAt={updatedAt}
        onRefresh={onRefresh}
        onOpen={onOpenSeries}
        onToggle={canManage ? onToggleSeries : undefined}
        onDelete={canManage ? onDeleteSeries : undefined}
      />
    </>
  );
}
