import { useEffect, useRef, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import { api } from "../../api";
import { productMessageText } from "../../apiError";
import { Button } from "../../components/ui/button";
import { storageErrorText } from "../../storageDisplay";
import type { StorageNodeStatus } from "../../storageTypes";
import { confirm, message } from "../../ui-kit/feedback";

// Reasons the check's own text already gives (the mount needs nothing, the
// node is offline): shown once, by the check.
const restated = new Set(["STORAGE_REMOUNT_NOT_NEEDED", "STORAGE_REMOUNT_NODE_OFFLINE"]);

type CommonT = (key: string, options?: Record<string, unknown>) => string;

/**
 * What the server's mount_options check says of a node: its words for a
 * warning or a check that did not run, nothing when the mount has the
 * storage's options or the check does not apply.
 */
export function mountOptionsText(tCommon: CommonT, n: StorageNodeStatus) {
  const check = n.checks.find((c) => c.id === "mount_options");
  return check?.message && (check.status === "warn" || check.status === "skip") ? { warn: check.status === "warn", text: productMessageText(tCommon, check.message) } : null;
}

/**
 * The mount_options check of one node and, with storages.manage, the remount that
 * applies the storage's options now (ADR 0116). Whether it can run and why
 * not are the server's (can_remount, remount_blocked); this only shows them
 * and sends the request.
 */
export default function StorageNodeMountOptions({ storageID, node, canManage, onChanged, empty = null }: {
  storageID: number;
  node: StorageNodeStatus;
  canManage: boolean;
  onChanged: () => void;
  /** What to show when the check says nothing. */
  empty?: ReactNode;
}) {
  const { t } = useTranslation("storage");
  const { t: tCommon } = useTranslation("common");
  const [result, setResult] = useState<{ ok: boolean; text: string } | null>(null);
  const confirmation = useRef<ReturnType<typeof confirm> | null>(null);
  useEffect(() => () => {
    confirmation.current?.destroy();
    confirmation.current = null;
  }, [canManage]);
  const options = mountOptionsText(tCommon, node);
  if (!options) return empty;
  const name = node.node_name || node.node_uuid;
  const remount = () => {
    const dialog = confirm({
      title: t("remount.confirmTitle", { node: name }),
      content: <p>{t("remount.confirmHelp")}</p>,
      okText: t("remount.action"),
      onOk: async () => {
        if (confirmation.current !== dialog) return;
        try {
          const { results } = await api.remountStorage(storageID, [node.node_uuid]);
          const mine = results.find((r) => r.node_uuid === node.node_uuid);
          if (mine?.remounted) {
            message.success(t("remount.done", { node: name }));
            setResult({ ok: true, text: t("remount.doneWith", { options: mine.mount_options ?? "" }) });
          } else {
            setResult({ ok: false, text: mine?.error ? productMessageText(tCommon, mine.error) : t("remount.noAnswer") });
          }
        } catch (e) {
          setResult({ ok: false, text: storageErrorText(t, e) });
        }
        onChanged();
      },
    });
    confirmation.current = dialog;
  };
  return (
    <div className="flex flex-col gap-1">
      <span className={options.warn ? "text-fg-warning" : undefined}>{options.text}</span>
      {canManage && (node.can_remount
        ? <span><Button variant="secondary" size="sm" onClick={remount}>{t("remount.action")}</Button></span>
        : node.remount_blocked && !restated.has(node.remount_blocked.code) && <span>{productMessageText(tCommon, node.remount_blocked)}</span>)}
      {result && <span role={result.ok ? "status" : "alert"} className={result.ok ? undefined : "text-fg-danger"}>{result.text}</span>}
    </div>
  );
}
