import { useTranslation } from "react-i18next";
import type { GPUClocks } from "../api";
import { Badge } from "./ui/badge";

// GPUClockState is a card's SM clock against its maximum and, beside it, each
// reason the server decoded for holding it back. A warning limit (thermal or
// hardware slowdown) means the card runs degraded; the power cap is normal
// under full load and reads as information.
export default function GPUClockState({ clocks }: { clocks?: GPUClocks }) {
  const { t } = useTranslation("gpus");
  if (!clocks) return <>-</>;
  const mhz = (value: number | null) => (value == null ? "-" : Math.round(value).toLocaleString());
  return (
    <span className="inline-flex flex-wrap items-center justify-start gap-1">
      <span className="tabular-nums">
        {mhz(clocks.sm_mhz)}{clocks.sm_max_mhz != null && ` / ${mhz(clocks.sm_max_mhz)}`} MHz
      </span>
      {(clocks.limits ?? []).map((limit) => (
        <Badge key={limit.code} status={limit.level === "warning" ? "warning" : "info"}>
          {t(`clockLimit.${limit.code}`, { defaultValue: limit.code })}
        </Badge>
      ))}
    </span>
  );
}
