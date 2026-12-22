import { forwardRef, type ComponentPropsWithoutRef } from "react";
import type { TFunction } from "i18next";
import { useTranslation } from "react-i18next";
import type { EligibleNode, Node } from "../../api";
import { nodeDisplayName, nodeRankAddress } from "../../nodeDisplay";
import NodePicker from "../../nodes/NodePicker";
import { nodeSelectable } from "./deployPlacementRefusal";
import { placementRefusalText } from "./deploySchedule";

const ONLINE = { state: ["online"] };

// eligibility is evaluate's per-node judgement of the draft; before the first
// evaluation (or where nothing evaluates, as in the deployment detail) every
// node counts as eligible.
function eligibility(t: TFunction<"deploy">, eligibleNodes: EligibleNode[] | undefined, node: Node) {
  const judged = eligibleNodes?.find((item) => item.uuid === node.uuid);
  const texts = (judged?.reasons ?? [])
    .map((reason) => placementRefusalText(t, reason))
    .filter(Boolean);
  const selectable = judged ? nodeSelectable(judged) : true;
  return {
    selectable,
    hint: judged?.manual_gpu_selection
      ? t("placementReason.manualGPUSelection", { gpus: judged.manual_gpu_count })
      : selectable ? "" : texts[0],
    reasons: texts.join(" · "),
  };
}

type Props = {
  eligibleNodes?: EligibleNode[];
  rankAddress?: { suffix: string; hint?: string };
  value?: string | string[];
  onChange?: (value: string | string[] | undefined) => void;
  mode?: "multiple";
  maxCount?: number;
  disabled?: boolean;
  allowClear?: boolean;
  placeholder?: string;
  style?: React.CSSProperties;
  "aria-label"?: string;
} & Pick<ComponentPropsWithoutRef<typeof NodePicker>, "id" | "aria-invalid" | "aria-describedby" | "aria-required">;

/**
 * EligibleNodePicker picks online nodes for a deployment draft, searched on
 * the server. An estimate-only refusal may still offer the card picker.
 * Disabled nodes show their first refusal beside the name and all reasons
 * in the option's title. A multi-node rank
 * (rankAddress) must also advertise an address the group can reach - its
 * compute network's IP, else its direct address.
 *
 * It works as a form control.
 */
const EligibleNodePicker = forwardRef<HTMLInputElement, Props>(function EligibleNodePicker({
  eligibleNodes,
  rankAddress,
  ...control
}, ref) {
  const { t } = useTranslation("deploy");
  const reachable = (node: Node) => !rankAddress || Boolean(nodeRankAddress(node));
  return (
    <NodePicker
      ref={ref}
      {...control}
      onChange={(value) => control.onChange?.(value)}
      filter={ONLINE}
      optionLabel={(node) => {
        const { hint } = eligibility(t, eligibleNodes, node);
        const label = `${nodeDisplayName(node)} · ${node.gpu_count} GPU${hint ? ` · ${hint}` : ""}`;
        return reachable(node) ? label : `${label} · ${rankAddress!.suffix}`;
      }}
      optionDisabled={(node) => !eligibility(t, eligibleNodes, node).selectable || !reachable(node)}
      optionTitle={(node) => {
        const { hint, reasons, selectable } = eligibility(t, eligibleNodes, node);
        return [selectable && hint, reasons, !reachable(node) && rankAddress?.hint].filter(Boolean).join(" · ");
      }}
    />
  );
});

export default EligibleNodePicker;
