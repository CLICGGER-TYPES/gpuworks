import { useState } from "react";
import { Button, Popconfirm, Tooltip, message } from "antd";
import { DeleteOutlined } from "@ant-design/icons";
import { useTranslation } from "react-i18next";
import { message as feedback } from "../../ui-kit/feedback";
import { api } from "../../api";
import { nodeRowName } from "../../nodeDisplay";
import { storageErrorText } from "../../storageDisplay";

/**
 * Deletes one model's files on one node (or, for a cache row, the node's cache
 * of it). The button is there only for admins (the callers decide) and is
 * disabled with the storage's name when the storage cannot be changed now.
 */
export function ModelNodeFileDelete({ modelId, fileId, path, deleteRoot, nodeUuid, nodeName, storageId, storageName, cache, writable, label, onDone }: {
  modelId: number;
  fileId?: number;
  path: string;
  deleteRoot?: string;
  nodeUuid: string;
  nodeName?: string;
  /** Absent for rows from before storages existed. */
  storageId?: number;
  storageName?: string;
  /** The row is a node's cache of a shared storage, not a copy of its own. */
  cache?: boolean;
  /** Whether the storage can be changed now. */
  writable: boolean;
  /** The button's name when it differs from "delete the model files on this node". */
  label?: string;
  onDone: () => void;
}) {
  const { t } = useTranslation("models");
  const buttonLabel = label ?? t("files.deleteOnNode");
  const [confirmed, setConfirmed] = useState<{ modelId: number; nodeUuid: string; storageId?: number; file: { id: number; path: string; root?: string } }>();
  const canDelete = writable && !!fileId;
  const remove = async () => {
    if (!confirmed) return;
    try {
      const result = await api.deleteModelOnNode(confirmed.modelId, confirmed.nodeUuid, confirmed.storageId, confirmed.file);
      if (result?.files_kept) feedback.warning(t("files.filesKept"), 8);
      else message.success(t("files.nodeDeleted"));
      onDone();
    } catch (e) {
      message.error(storageErrorText(t, e));
    }
  };
  const button = <Button danger type="text" size="small" icon={<DeleteOutlined />} aria-label={buttonLabel} title={writable ? buttonLabel : undefined} disabled={!canDelete} />;
  const shown = confirmed?.file ?? { path, root: deleteRoot };
  return (
    <Popconfirm
      title={t("files.deleteOnNodeConfirm", { node: nodeRowName({ node_name: nodeName, node_uuid: nodeUuid }) })}
      description={<>{t(cache ? "files.deleteCacheDescription" : "files.deleteOnNodeDescription")} <code>{shown.root ? `${shown.root.replace(/\/$/, "")}/${shown.path}` : shown.path}</code></>}
      okText={t("action.delete")}
      cancelText={t("action.cancel")}
      okButtonProps={{ danger: true }}
      disabled={!canDelete}
      onOpenChange={(open) => setConfirmed(open && fileId ? { modelId, nodeUuid, storageId, file: { id: fileId, path, ...(deleteRoot && { root: deleteRoot }) } } : undefined)}
      onConfirm={() => void remove()}
    >
      {writable ? button : <Tooltip title={t("storageDelete.readOnly", { storage: storageName })}>{button}</Tooltip>}
    </Popconfirm>
  );
}
