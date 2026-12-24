import { useLocation, useNavigate } from "react-router-dom";
import { RecordBar } from "./TemplateDetail";
import { templateDetailPath } from "./TemplateCatalogTable";

export type LocalRow = { model: string; copy?: string };

export function LocalRecordBar({ source, query, model, copy, busy }: {
  source: "mine" | "builtin"; query: string; model?: string; copy?: string; busy?: boolean;
}) {
  const { state } = useLocation();
  const navigate = useNavigate();
  const rows: LocalRow[] = state?.templateRows ?? [];
  const index = rows.findIndex(row => copy ? row.copy === copy : !row.copy && row.model === model);
  const params = new URLSearchParams(query);
  params.delete("copy_id");
  const move = (i: number) => {
    const row = rows[i];
    if (row.copy) {
      params.set("copy_id", row.copy);
      if (!params.has("origin")) params.set("origin", "all");
    }
    navigate(row.copy ? "/inference-templates?" + params : templateDetailPath(row.model, params.toString()), { replace: true, state });
  };
  return <RecordBar source={source} busy={busy} position={{ index, count: rows.length, move }}
    close={() => navigate("/inference-templates" + (params.size ? "?" + params : ""), {
      replace: true, state: { ...state, focusModel: copy ?? model },
    })} />;
}
