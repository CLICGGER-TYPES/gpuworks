import { useEffect, useState } from "react";
import { Link } from "react-router-dom";
import { Button } from "../../components/ui/button";
import ResourceTable, { type ResourceColumn } from "../../components/resourceTable/ResourceTable";
import { ConfirmPopover } from "../../ui-kit/ConfirmPopover";
import { ConsoleIcon } from "../../ui-kit/consoleIcons";
import { Notice } from "../../ui-kit/Notice";
import { OptionSelect } from "../../ui-kit/OptionSelect";
import { Pager } from "../../ui-kit/Pager";
import type {
  ImageCatalogEntry,
  ImageInspection,
  ImageSeries,
  ImageNode,
} from "../../api";
import DetailDrawer from "../../components/detail/DetailDrawer";
import DetailSection from "../../components/detail/DetailSection";
import { manifestGrants, useConsoleActions } from "../../extensions/featureAccess";
import ImageNodeTable from "./ImageNodeTable";
import { VersionExtra } from "./ImageVersionColumns";
import ImageBuiltInConfig from "./ImageBuiltInConfig";
import { digestMismatchNodes } from "./ImagePageHelpers";
import { useTranslation } from "react-i18next";

const VERSIONS_PER_PAGE = 8;
type Props = {
  detail: ImageSeries | null;
  onClose: () => void;
  /**
   * The series' versions. Until GET /images/{series_id} answers these are the
   * catalog list's rows, which carry counts but no node rows.
   */
  detailVersions: ImageCatalogEntry[];
  /** Set while the series detail, the only source of node rows, is being read. */
  nodesLoading: boolean;
  versionColumns: ResourceColumn<ImageCatalogEntry>[];
  selectedVersion: ImageCatalogEntry | null;
  setSelectedVersion: (version: ImageCatalogEntry) => void;
  // The last node inspection of the selected version, if any: read on
  // request and shown as the image's own configuration, never stored.
  inspection: { nodeUUID: string; result: ImageInspection } | null;
  nodeName: (nodeUUID: string) => string;
  inspecting: string | null;
  availablePeer: (version: ImageCatalogEntry, target: ImageNode) => boolean;
  modeFor: (
    version: ImageCatalogEntry,
    target: ImageNode,
  ) => string;
  setMode: (
    version: ImageCatalogEntry,
    nodeUUID: string,
    mode: string,
  ) => void;
  pullVersion: (
    version: ImageCatalogEntry,
    nodeUUID: string,
    retry?: boolean,
  ) => void;
  probeImage: (version: ImageCatalogEntry, nodeUUID: string, sourceNode: string) => Promise<unknown>;
  syncFromPeer: (
    version: ImageCatalogEntry,
    nodeUUID: string,
    sourceNode: string,
    rateLimitKiB: number,
  ) => Promise<void>;
  pullFromURL: (
    version: ImageCatalogEntry,
    nodeUUID: string,
    url: string,
    relay: boolean,
  ) => Promise<void>;
  importFromPath: (version: ImageCatalogEntry, nodeUUID: string, path: string, replace: boolean) => Promise<void>;
  inspectVersion: (version: ImageCatalogEntry, nodeUUID: string) => void;
  cancelTransfer: (version: ImageCatalogEntry, nodeUUID: string) => void;
  removeFromNode: (version: ImageCatalogEntry, nodeUUID: string) => void;
  repullVersion: (version: ImageCatalogEntry, nodeUUID: string) => void;
  /** Removes a community or custom series; system series have no delete. */
  deleteSeries: (series: ImageSeries) => void;
  /** Removes a community or custom version; system versions have no delete. */
  deleteVersion: (version: ImageCatalogEntry) => void;
};

export default function ImageDetailDrawer({
  detail,
  onClose,
  detailVersions,
  nodesLoading,
  versionColumns,
  selectedVersion,
  setSelectedVersion,
  inspection,
  nodeName,
  inspecting,
  availablePeer,
  modeFor,
  setMode,
  pullVersion,
  probeImage,
  syncFromPeer,
  pullFromURL,
  importFromPath,
  inspectVersion,
  cancelTransfer,
  removeFromNode,
  repullVersion,
  deleteSeries,
  deleteVersion,
}: Props) {
  const { t } = useTranslation("images");
  const [tab, setTab] = useState("versions");
  const [page, setPage] = useState(1);
  const versionPage = Math.min(page, Math.max(1, Math.ceil(detailVersions.length / VERSIONS_PER_PAGE)));
  useEffect(() => setPage(1), [detail?.id]);
  // Picking a version, by its row or its link, is asking where it is: the
  // node tab opens on it. A series opened on a version (after an import)
  // opens there too.
  useEffect(() => setTab(selectedVersion ? "nodes" : "versions"), [detail?.id]);
  useEffect(() => {
    if (selectedVersion) setTab("nodes");
  }, [selectedVersion?.id]);
  // System rows are maintained by the catalog manifest: no delete here.
  const { actions, manifest } = useConsoleActions();
  const editable = actions.has("images.manage") && Boolean(detail && detail.source !== "official");
  const mismatched = detailVersions
    .map((version) => ({ version, nodes: digestMismatchNodes(version) }))
    .filter((item) => item.nodes > 0);
  const openVersion = (version: ImageCatalogEntry) => {
    setSelectedVersion(version);
    setTab("nodes");
  };
  return (
    <DetailDrawer
      className="image-typography"
      open={!!detail}
      onClose={onClose}
      title={detail ? detail.name : t("detail.fallbackTitle")}
      subtitle={detail ? [detail.engine || "-", detail.framework].filter(Boolean).join(" · ") : undefined}
      extra={
        editable &&
        detail && (
          <ConfirmPopover
            destructive
            title={t("seriesTable.deleteTitle", { name: detail.name })}
            confirmText={t("common.delete")}
            cancelText={t("common.cancel")}
            onConfirm={() => deleteSeries(detail)}
            trigger={<Button size="sm" variant="secondary" className="text-fg-danger" leadingIcon={ConsoleIcon.delete}>{t("detail.deleteSeries")}</Button>}
          >
            <p className="text-label text-fg-muted">{t("seriesTable.deleteDescription")}</p>
          </ConfirmPopover>
        )
      }
      activeTab={tab}
      onTabChange={setTab}
      tabs={
        detail
          ? [
              {
                key: "versions",
                label: t("detail.tab.versions"),
                count: detailVersions.length,
                // The table is the tab's only block: a section title would repeat the tab's.
                children: (
                  <>
                    {mismatched.map(({ version, nodes }) => (
                      <Notice
                        key={version.id}
                        tone="warning"
                        className="mb-2"
                        title={t("detail.digestMismatch", { ref: version.image_ref, nodes })}
                      />
                    ))}
                    <p className="mb-2 text-label text-fg-muted">
                      {t("detail.versionHint")}
                    </p>
                    <ResourceTable
                      tableId="image-versions"
                      rowKey="id"
                      columnSettings={false}
                      columns={versionColumns}
                      data={detailVersions.slice((versionPage - 1) * VERSIONS_PER_PAGE, versionPage * VERSIONS_PER_PAGE)}
                      expandable={{ expandedRowRender: row => <VersionExtra row={row} t={t} /> }}
                      pagination={false}
                      onRow={row => ({
                        onClick: () => openVersion(row),
                        className: [
                          "cursor-pointer",
                          row.effective_enabled === false && "image-version-disabled",
                          row.id === selectedVersion?.id && "image-version-selected",
                        ].filter(Boolean).join(" "),
                      })}
                    />
                    {detailVersions.length > VERSIONS_PER_PAGE && (
                      <Pager page={versionPage} pageSize={VERSIONS_PER_PAGE} total={detailVersions.length} onChange={setPage} />
                    )}
                  </>
                ),
              },
              {
                key: "nodes",
                label: t("detail.tab.nodes"),
                children: (
                  <>
                    <DetailSection
                      title={t("detail.nodeDistribution")}
                      extra={
                        editable && selectedVersion ? (
                          <ConfirmPopover
                            destructive
                            title={t("versionTable.deleteTitle", { ref: selectedVersion.image_ref })}
                            confirmText={t("common.delete")}
                            cancelText={t("common.cancel")}
                            onConfirm={() => deleteVersion(selectedVersion)}
                            trigger={<Button size="sm" variant="secondary" className="text-fg-danger" leadingIcon={ConsoleIcon.delete}>{t("detail.deleteVersion")}</Button>}
                          >
                            <p className="text-label text-fg-muted">{t("versionTable.deleteDescription")}</p>
                          </ConfirmPopover>
                        ) : null
                      }
                    >
                      <div className="mb-3 flex items-center gap-2">
                        <span className="shrink-0 text-body text-fg-muted">{t("detail.version")}</span>
                        <div className="min-w-0 flex-1">
                          <OptionSelect
                            size="sm"
                            placeholder={t("detail.selectVersion")}
                            aria-label={t("detail.version")}
                            value={selectedVersion ? String(selectedVersion.id) : undefined}
                            onChange={id => {
                              const version = detailVersions.find((item) => String(item.id) === id);
                              if (version) setSelectedVersion(version);
                            }}
                            options={detailVersions.map((version) => ({ value: String(version.id), label: version.image_ref }))}
                          />
                        </div>
                      </div>
                      {/* With no version chosen the picker's placeholder is the prompt. */}
                      {selectedVersion && (
                        <>
                          <ImageNodeTable
                            selectedVersion={selectedVersion}
                            loading={nodesLoading}
                            inspecting={inspecting}
                            availablePeer={availablePeer}
                            modeFor={modeFor}
                            setMode={setMode}
                            pullVersion={pullVersion}
                            probeImage={probeImage}
                            syncFromPeer={syncFromPeer}
                            pullFromURL={pullFromURL}
                            importFromPath={importFromPath}
                            inspectVersion={inspectVersion}
                            cancelTransfer={cancelTransfer}
                            removeFromNode={removeFromNode}
                            repullVersion={repullVersion}
                          />
                          <p className="mt-2 text-label text-fg-muted">
                            {t("nodeTable.autoNote")} {manifestGrants(manifest, "pull.read") && <Link className="text-fg-brand underline" to="/settings#pull">{t("nodeTable.autoNoteLink")}</Link>}
                          </p>
                        </>
                      )}
                    </DetailSection>
                    {/* The card carries its own title; a section around it would repeat it. */}
                    {selectedVersion && (
                      <div className="detail-cards">
                        <ImageBuiltInConfig version={selectedVersion} inspection={inspection} nodeName={nodeName} />
                      </div>
                    )}
                  </>
                ),
              },
            ]
          : undefined
      }
    />
  );
}
