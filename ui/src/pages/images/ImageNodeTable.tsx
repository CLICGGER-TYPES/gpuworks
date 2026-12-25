import { manifestGrants, useConsoleActions } from "../../extensions/featureAccess";
import { Button } from "../../components/ui/button";
import { PeerTransferDetails } from "../../components/peerTransfer/PeerTransferDetails";
import { productMessageText } from "../../apiError";
import ResourceTable, { storedPageSize, type ResourceColumn } from "../../components/resourceTable/ResourceTable";
import { Select, SelectContent, SelectItem, SelectTrigger } from "../../components/ui/select";
import { Tooltip } from "../../components/ui/tooltip";
import { ConfirmPopover } from "../../ui-kit/ConfirmPopover";
import InstanceLaunchValue from "../InstanceLaunchValue";
import { useEffect, useState } from "react";
import type { ImageCatalogEntry, ImageNode } from "../../api";
import { useTranslation } from "react-i18next";
import { agoText } from "../../format";
import { formatTime } from "../../i18n/datetime";
import {
  archiveURLDialogValue,
  autoSourceValue,
  bytes,
  imageSourceOptions,
  isArchiveURL,
  peerSources,
  registryName,
  shortDigest,
  stateTag,
} from "./ImagePageHelpers";
import ImageArchiveURLDialog from "./ImageArchiveURLDialog";
import ImagePeerSyncDialog from "./ImagePeerSyncDialog";
import ImageArchivePathDialog from "./ImageArchivePathDialog";
import { Badge } from "../../components/ui/badge";
import { Progress } from "../../ui-kit/Progress";

const tableId = "image-node-distribution";
type FetchMode = "peer" | string;

type Props = {
  /** A version read from the series detail: only it carries node rows. */
  selectedVersion: ImageCatalogEntry;
  /** Set while the series detail is still being read. */
  loading?: boolean;
  inspecting: string | null;
  availablePeer: (version: ImageCatalogEntry, target: ImageNode) => boolean;
  modeFor: (version: ImageCatalogEntry, target: ImageNode) => FetchMode;
  setMode: (
    version: ImageCatalogEntry,
    nodeUUID: string,
    mode: FetchMode,
  ) => void;
  pullVersion: (
    version: ImageCatalogEntry,
    nodeUUID: string,
    retry?: boolean,
  ) => void;
  /** Verifies a direct or relayed peer connection; rejects with the reason. */
  probeImage: (version: ImageCatalogEntry, nodeUUID: string, sourceNode: string) => Promise<unknown>;
  /**
   * Starts (or retries) a peer copy from sourceNode. Rejecting leaves the
   * dialog open with the reason on screen.
   */
  syncFromPeer: (
    version: ImageCatalogEntry,
    nodeUUID: string,
    sourceNode: string,
    rateLimitKiB: number,
  ) => Promise<void>;
  /**
   * Records an archive address on the image and asks this node to fetch it.
   * Rejecting leaves the dialog open with the reason on screen.
   */
  pullFromURL: (
    version: ImageCatalogEntry,
    nodeUUID: string,
    url: string,
    relay: boolean,
  ) => Promise<void>;
  importFromPath: (version: ImageCatalogEntry, nodeUUID: string, path: string, replace: boolean) => Promise<void>;
  inspectVersion: (version: ImageCatalogEntry, nodeUUID: string) => void;
  /** Stops a transfer that is still running on that node. */
  cancelTransfer: (version: ImageCatalogEntry, nodeUUID: string) => void;
  /** Deletes the image from that node and marks the row absent again. */
  removeFromNode: (version: ImageCatalogEntry, nodeUUID: string) => void;
  /**
   * Pulls a rolling tag again on a node that already holds it, so the node
   * picks up whatever the tag points at upstream now.
   */
  repullVersion: (version: ImageCatalogEntry, nodeUUID: string) => void;
};

export default function ImageNodeTable({
  selectedVersion,
  loading = false,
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
}: Props) {
  const { actions, manifest } = useConsoleActions();
  const canObserveTransfers = manifestGrants(manifest, "fleet.read");
  const canManage = actions.has("images.manage");
  const canDistribute = actions.has("images.distribute");
  // URL preview and local file loads also require catalog management.
  const canLoadArchive = canDistribute && canManage;
  const { t } = useTranslation("images");
  const { t: common } = useTranslation("common");
  // The archive dialog is the one place an address is entered, resolved and
  // confirmed, so it also owns the per-node relay choice: one node can reach
  // the mirror while its neighbour cannot.
  const [dialog, setDialog] = useState<{
    version: ImageCatalogEntry;
    row: ImageNode;
    url: string;
  } | null>(null);
  // Peer sync is chosen, probed and rate limited in its own dialog, like the
  // URL fetch: the choices belong to one transfer, not to the table row.
  const [peerDialog, setPeerDialog] = useState<{ version: ImageCatalogEntry; row: ImageNode } | null>(null);
  const [pathDialog, setPathDialog] = useState<{ version: ImageCatalogEntry; row: ImageNode } | null>(null);
  useEffect(() => {
    if (!canLoadArchive) {
      setDialog(null);
      setPathDialog(null);
    }
    if (!canDistribute) setPeerDialog(null);
  }, [canDistribute, canLoadArchive]);
  const declaredArchiveURL = (version: ImageCatalogEntry) =>
    (version.registry_sources ?? []).find((entry) => isArchiveURL(entry)) || "";
  // Each row names its node; the page lists no nodes of its own.
  const nodeLabel = (row: ImageNode) => row.node_name || row.node_uuid.slice(0, 12);
  // Automatic first (the default), then a copy from another node when one
  // holds the image, then the archive addresses and the URL action.
  const sourceOptions = (row: ImageNode) => {
    const [automatic, ...archives] = imageSourceOptions(selectedVersion.registry_sources, t);
    return [
      automatic,
      ...(availablePeer(selectedVersion, row)
        ? [{ value: "peer", label: t("nodeTable.peerOption") }]
        : []),
      ...(canLoadArchive ? [...archives, { value: "local", label: t("nodeTable.localOption") }] : []),
    ];
  };
  const sourceMode = (row: ImageNode) => {
    const mode = modeFor(selectedVersion, row);
    return canLoadArchive || mode === "peer" ? mode : autoSourceValue;
  };
  const sourceLabels = new Map([
    ["local", t("nodeTable.sourceLocal")], ["runtime", t("nodeTable.sourceRuntime")],
    ["offline", t("nodeTable.offline")], ["url", t("nodeTable.sourceURL")], ["url-relay", t("nodeTable.sourceURLRelay")],
    ["quay", "Quay"], ["huaweicloud", "Huawei Cloud"], ["mirror", t("nodeTable.sourceMirror")],
  ]);
  const recordedSource = (row: ImageNode) => {
    const active = row.state !== "present";
    const source = row.source?.trim();
    if (row.source_node_uuid) {
      const node = row.source_node_name || row.source_node_uuid.slice(0, 8);
      return <Badge size="sm" color="cyan">{t("nodeTable.peerFrom", { node })}</Badge>;
    }
    if (source) {
      const label = sourceLabels.get(source) ?? (source === "direct" ? registryName(selectedVersion.image_ref)
        : source.includes("/") && !source.includes("://") ? registryName(source) : source);
      return <Badge size="sm" status={active ? "info" : undefined} title={source}>
        {row.state === "pulling" ? t("nodeTable.pullingFrom", { source: label }) : label}
      </Badge>;
    }
    if (active) {
      const key = row.state === "pulling" ? "nodeTable.pullingPending" : "nodeTable.sourceUnknown";
      return <span className="text-fg-muted">{t(key)}</span>;
    }
    return (
      <Tooltip content={t("nodeTable.sourceUnknownHelp")}>
        <span className="text-fg-muted">{t("nodeTable.sourceUnknown")}</span>
      </Tooltip>
    );
  };
  // The row's own facts beyond its state, and the actions on an image the node
  // already holds: one step down from the row, so the row keeps to what the
  // table is read for and the actions that move bytes (detailDrawer.css).
  const renderExtra = (row: ImageNode) => {
    const canRepull = canDistribute && row.state === "present" && selectedVersion.rolling_tag;
    const displayMessage = row.transfer_error_code
      ? productMessageText(common, { code: row.transfer_error_code, params: { reason: row.message ?? "" }, message: row.message ?? "" }) : row.message;
    const at = row.updated_at ? Date.parse(row.updated_at) : NaN;
    return (
      <div className="image-node-extra">
        <dl className="detail-extra image-node-facts">
          <div>
            <dt>{t("nodeTable.column.digest")}</dt>
            <dd>{row.image_digest_id ? <InstanceLaunchValue copy={{ label: t("nodeTable.copyDigest"), text: row.image_digest_id }}>{shortDigest(row.image_digest_id)}</InstanceLaunchValue> : "—"}</dd>
          </div>
          <div>
            <dt>{t("nodeTable.column.updated")}</dt>
            <dd>
              {Number.isNaN(at) ? "—" : (
                <Tooltip content={formatTime(row.updated_at)}>
                  <span>{agoText(t, Math.max(0, (Date.now() - at) / 1000))}</span>
                </Tooltip>
              )}
            </dd>
          </div>
          <div>
            <dt>UUID</dt>
            <dd><InstanceLaunchValue copy={{ label: t("nodeTable.copyUUID") }}>{row.node_uuid}</InstanceLaunchValue></dd>
          </div>
          <div className="image-node-message">
            <dt>{t("nodeTable.column.message")}</dt>
            <dd><span className={row.state === "failed" || row.transfer_error_code ? "text-fg-warning" : undefined}>{displayMessage || "—"}</span></dd>
          </div>
          {row.transfer_id && (!row.source_node_uuid || !canObserveTransfers) && (
            <div className="image-node-message">
              <dt>{common("peerTransfer.transferId")}</dt>
              <dd><code>{row.transfer_id}</code></dd>
            </div>
          )}
        </dl>
        {canObserveTransfers && row.transfer_id && row.source_node_uuid && (
          <PeerTransferDetails
            key={row.transfer_id}
            transferId={row.transfer_id}
            transferErrorCode={row.transfer_error_code}
            showEmptyFields
          />
        )}
        {(canManage || canRepull) && <div className="detail-extra-actions flex flex-wrap items-center gap-2">
          {canManage && <Tooltip content={t("nodeTable.inspectHelp")}>
            <span tabIndex={row.state === "present" ? undefined : 0}>
              <Button
                type="button" size="sm" variant="tertiary"
                disabled={row.state !== "present"}
                loading={inspecting === `${selectedVersion.id}:${row.node_uuid}`}
                onClick={() => inspectVersion(selectedVersion, row.node_uuid)}
              >
                {t("nodeTable.refreshInspect")}
              </Button>
            </span>
          </Tooltip>}
          {row.state === "present" && canLoadArchive ? (
            <Button type="button" size="sm" variant="tertiary" onClick={(event) => { event.stopPropagation(); setPathDialog({ version: selectedVersion, row }); }}>
              {t("nodeTable.localDialog.replace")}
            </Button>
          ) : null}
          {canRepull ? (
            <Tooltip content={t("nodeTable.repullHelp")}>
              <Button
                size="sm" variant="tertiary"
                onClick={(event) => {
                  event.stopPropagation();
                  repullVersion(selectedVersion, row.node_uuid);
                }}
              >
                {t("nodeTable.repull")}
              </Button>
            </Tooltip>
          ) : null}
          {row.state === "present" && canManage ? (
            <ConfirmPopover
              destructive
              title={t("nodeTable.removeConfirm", { ref: selectedVersion.image_ref, node: nodeLabel(row) })}
              confirmText={t("nodeTable.removeConfirmOk")}
              cancelText={t("common.cancel")}
              onConfirm={() => removeFromNode(selectedVersion, row.node_uuid)}
              trigger={<Button type="button" size="sm" variant="tertiary" className="text-fg-danger">{t("nodeTable.remove")}</Button>}
            >
              <p>{t("nodeTable.removeImpact")}</p>
            </ConfirmPopover>
          ) : null}
        </div>}
      </div>
    );
  };
  const nodeColumns: ResourceColumn<ImageNode>[] = [
    {
      title: t("nodeTable.column.node"),
      key: "node",
      dataIndex: "node_uuid",
      width: 128,
      render: (value: string, row: ImageNode) => {
        return (
          <div className="image-node-name">
            <div className="truncate" title={nodeLabel(row)}>{nodeLabel(row)}</div>
            <code className="text-fg-muted">{value.slice(0, 12)}</code>
          </div>
        );
      },
    },
    {
      title: t("nodeTable.column.status"),
      key: "state",
      width: 82,
      className: "image-node-state",
      dataIndex: "state",
      render: (value: string) => stateTag(t, value),
    },
    {
      title: t("nodeTable.column.progress"),
      key: "progress",
      className: "image-node-progress-cell pe-1",
      width: 130,
      render: (_: unknown, row: ImageNode) => {
        if (row.state !== "pulling" && row.state !== "syncing") {
          return <span className="text-fg-muted">—</span>;
        }
        if (row.source === "local") return <span className="text-fg-muted">{t("nodeTable.localLoading")}</span>;
        if (row.source === "runtime") return <span className="text-fg-muted">{t("nodeTable.namespaceCopy", { size: bytes(row.transferred_bytes || 0) })}</span>;
        const expected = row.size_bytes || selectedVersion.size_bytes || 0;
        const done = row.transferred_bytes || 0;
        const percent = expected > 0 ? Math.min(100, Math.round((done / expected) * 100)) : undefined;
        return (
          <div className="image-node-progress">
            {percent !== undefined && (
              <div className="image-node-progress-bar">
                <Progress value={percent} label={t("nodeTable.column.progress")} />
                <span>{percent}%</span>
              </div>
            )}
            <div>
              <span className="whitespace-nowrap">{bytes(done)}</span>
              {expected > 0 && <> <span className="whitespace-nowrap">/ {bytes(expected)}</span></>}
            </div>
            {!!row.rate_bps && <span className="whitespace-nowrap">{bytes(row.rate_bps)}/s</span>}
          </div>
        );
      },
    },
    {
      title: t("nodeTable.column.source"),
      key: "source",
      width: 190,
      className: "image-node-source",
      render: (_: unknown, row: ImageNode) =>
        !canDistribute || row.state === "present" || row.state === "pulling" || row.state === "syncing" ? recordedSource(row) : (
          // A click in the picker must not also expand the row.
          <span onClick={(event) => event.stopPropagation()}>
            <Select size="sm" value={sourceMode(row)} onValueChange={(value) => setMode(selectedVersion, row.node_uuid, value)}>
              <SelectTrigger aria-label={t("nodeTable.column.source")} />
              <SelectContent>
                {sourceOptions(row).map((option) => (
                  <SelectItem key={option.value} value={option.value}
                    title={"title" in option ? option.title : undefined}>{option.label}</SelectItem>
                ))}
              </SelectContent>
            </Select>
          </span>
        ),
    },
    {
      title: t("nodeTable.column.actions"),
      key: "action",
      className: "image-node-action",
      width: 104,
      render: (_: unknown, row: ImageNode) => {
        if (row.state === "present") return null;
        if (row.state === "pulling" || row.state === "syncing") {
          return (
            <Button
              size="sm"
              variant="tertiary" className="text-fg-danger"
              onClick={(event) => {
                event.stopPropagation();
                cancelTransfer(selectedVersion, row.node_uuid);
              }}
            >
              {t("nodeTable.cancel")}
            </Button>
          );
        }
        const mode = sourceMode(row);
        return (
          <Button
            size="sm" variant="tertiary"
            onClick={(event) => {
              event.stopPropagation();
              const chosen = imageSourceOptions(selectedVersion.registry_sources, t)
                .find((option) => option.value === mode);
              // A URL is fetched through the dialog: it asks for the
              // address, resolves it and refuses an archive that carries a
              // different image. A failed URL transfer reopens it on the
              // address this image already declares.
              const retriedURL =
                canLoadArchive && row.state === "failed" && /^url(-relay)?$/.test(row.source || "")
                  ? declaredArchiveURL(selectedVersion)
                  : "";
              if (mode === "local") {
                setPathDialog({ version: selectedVersion, row });
                return;
              }
              if (mode === "peer") {
                setPeerDialog({ version: selectedVersion, row });
                return;
              }
              if (isArchiveURL(mode) || chosen?.opensDialog || retriedURL) {
                setDialog({
                  version: selectedVersion,
                  row,
                  url: isArchiveURL(mode) ? mode : retriedURL,
                });
                return;
              }
              pullVersion(selectedVersion, row.node_uuid, row.state === "failed");
            }}
          >
            {/* The label names what the click does, not what happened last
                time: a URL fetch opens the dialog again, so it stays the URL
                action even after a failure. */}
            {isArchiveURL(mode) ||
            mode === archiveURLDialogValue
              ? t("nodeTable.pullFromURL")
              : mode === "peer"
                ? t("nodeTable.peerAction")
                : mode === "local"
                  ? t("nodeTable.localAction")
                  : t("nodeTable.pull")}
          </Button>
        );
      },
    },
  ];
  return (
    <>
      <div className="image-node-table">
        <ResourceTable
          tableId={tableId}
          rowKey="node_uuid"
          columns={canDistribute ? nodeColumns : nodeColumns.filter(column => column.key !== "action")}
          data={selectedVersion.nodes}
          loading={loading}
          columnSettings={false}
          expandable={{ expandRowByClick: true, expandedRowRender: renderExtra }}
          pageResetKey={String(selectedVersion.id)}
          pagination={(selectedVersion.nodes?.length ?? 0) <= storedPageSize(tableId, 20) ? false : undefined}
        />
      </div>
      {canLoadArchive && pathDialog && (
        <ImageArchivePathDialog
          replace={pathDialog.row.state === "present"}
          imageRef={pathDialog.version.image_ref}
          nodeLabel={nodeLabel(pathDialog.row)}
          onCancel={() => setPathDialog(null)}
          onStart={async (path) => {
            await importFromPath(pathDialog.version, pathDialog.row.node_uuid, path, pathDialog.row.state === "present");
            setPathDialog(null);
          }}
        />
      )}
      {canLoadArchive && <ImageArchiveURLDialog
        open={Boolean(dialog)}
        version={dialog?.version ?? null}
        nodeLabel={dialog ? nodeLabel(dialog.row) : ""}
        initialURL={dialog?.url ?? ""}
        onCancel={() => setDialog(null)}
        onStart={async (url, relay) => {
          if (!dialog) return;
          await pullFromURL(dialog.version, dialog.row.node_uuid, url, relay);
          setDialog(null);
        }}
      />}
      {canDistribute && <ImagePeerSyncDialog
        open={Boolean(peerDialog)}
        version={peerDialog?.version ?? null}
        nodeLabel={peerDialog ? nodeLabel(peerDialog.row) : ""}
        sources={peerDialog ? peerSources(peerDialog.version, peerDialog.row).map((peer) => ({
          uuid: peer.node_uuid,
          label: nodeLabel(peer),
        })) : []}
        // A retry offers the failed attempt's source and limit again; the
        // operator can still change either before probing.
        initialSource={peerDialog?.row.state === "failed" ? peerDialog.row.source_node_uuid : undefined}
        initialRateKiB={peerDialog?.row.state === "failed" ? peerDialog.row.last_rate_limit_kib_s : undefined}
        onCancel={() => setPeerDialog(null)}
        onProbe={(sourceNode) => (peerDialog ? probeImage(peerDialog.version, peerDialog.row.node_uuid, sourceNode) : Promise.resolve())}
        onStart={async (sourceNode, rateLimitKiB) => {
          if (!peerDialog) return;
          await syncFromPeer(peerDialog.version, peerDialog.row.node_uuid, sourceNode, rateLimitKiB);
          setPeerDialog(null);
        }}
      />}
    </>
  );
}
