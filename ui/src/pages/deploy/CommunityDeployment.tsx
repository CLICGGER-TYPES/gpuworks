import { useEffect, useRef, useState } from "react";
import { useNavigate } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { api, type CommunityCopy, type CommunityCheck, type CommunityEvaluation, type EngineParamSpec, type InferenceSpec, type ModelListItem } from "../../api";
import { APIError, apiErrorText } from "../../apiError";
import { Button } from "../../components/ui/button";
import { DetailList } from "../../components/ui/detail-list";
import { Select, SelectContent, SelectItem, SelectTrigger } from "../../components/ui/select";
import { Input } from "../../components/ui/input";
import { Notice } from "../../ui-kit/Notice";
import { CopyIdentity, Risks } from "../inferenceTemplates/CommunityReview";
import { sameRelease } from "../inferenceTemplates/communityLinks";
import { Fact } from "../inferenceTemplates/SpecFacts";
import { memoryContractHintNote, scheduleText } from "./deploySchedule";

interface Props {
  embedded?: boolean;
  stageID?: string;
  copy: CommunityCopy;
  spec: InferenceSpec;
  params: EngineParamSpec[];
  weights: ModelListItem[];
  setSaving: (saving: boolean) => void;
}

// Only override an unambiguous scalar flag from the server's dictionary.
// Keep switches, commands and unknown arguments in the signed template.
function fieldsFor(args: string[], params: EngineParamSpec[]) {
  const fields: { param: EngineParamSpec; original: string }[] = [];
  for (let i = 0; i < args.length; i++) {
    const param = params.find(p => p.flag === args[i]);
    if (!param || param.layout === "hidden" || !["number", "integer", "string"].includes(param.type)) continue;
    if (args.indexOf(param.flag) !== args.lastIndexOf(param.flag)) continue;
    const original = args[i + 1];
    if (original == null || original.startsWith("--")) continue;
    fields.push({ param, original });
    i++;
  }
  return fields;
}

interface Draft {
  stage_id?: string;
  template_id: number;
  template_spec_source: string;
  template_spec_name: string;
  model_id: number;
  placement_mode?: "auto";
  node_uuid?: string;
  served_name?: string;
  quick_params?: Record<string, string | number>;
}

interface Review {
  body: Draft;
  plan: CommunityEvaluation;
  check: CommunityCheck;
  key: string;
}

// Only the scheduler can say whether an idle node would fit. A candidate's
// available memory describes current occupancy, never the idle limit.
function memoryFigures(value: unknown) {
  if (!value || typeof value !== "object") return;
  const { required_gib: required, available_gib: available } = value as Record<string, unknown>;
  const valid = (n: unknown) => (typeof n === "string" || typeof n === "number")
    && /^\d+(\.\d+)?$/.test(String(n)) && Number.isFinite(Number(n));
  if (valid(required) && valid(available)) return { required: String(required), available: String(available) };
}

function currentMemory(plan: CommunityEvaluation, node?: string) {
  for (const candidate of plan.candidates ?? []) {
    if (candidate.ok || (node && candidate.node_name !== node && candidate.node_uuid !== node)) continue;
    const reason = candidate.reason ?? candidate.plan?.message;
    if (typeof reason !== "object" || reason?.code !== "no_fit") continue;
    const figures = memoryFigures(reason.params);
    if (figures) return { ...figures, node: candidate.node_name };
  }
}

export default function CommunityDeployment({ copy, spec, params, weights, setSaving, embedded, stageID }: Props) {
  const { t } = useTranslation("inferenceTemplates");
  const { t: common } = useTranslation("common");
  const { t: deploy } = useTranslation("deploy");
  const navigate = useNavigate();
  function evaluationError(error: APIError, plan?: CommunityEvaluation) {
    const { code, params } = error;
    if (code === "DEPLOYMENT_BLOCKED") {
      const now = plan && currentMemory(plan);
      if (now) return t("market.memoryBusy", { ...now, node: now.node || t("market.candidateNode") });
      const candidate = plan?.candidates?.find(item => !item.ok);
      const reason = candidate?.reason ?? candidate?.plan?.message;
      if (typeof reason === "object" && (reason?.code === "no_free_gpu" ||
          (reason?.code === "insufficient_empty_gpus" && ["gpus", "available", "tp", "pp", "required_gib"].every(key => reason.params?.[key] != null)))) {
        return scheduleText(deploy, reason);
      }
      return t("market.planBlocked");
    }
    if (code === "DEPLOYMENT_NEVER_FITS") {
      const idle = params?.reason === "no_fit" && memoryFigures(params.reason_params);
      if (!idle) return t("market.noCapacity");
      const node = typeof params.node === "string" ? params.node : "";
      const now = node && plan && currentMemory(plan, node);
      return [
        t("market.memoryLimit", { ...idle, node: node || t("market.candidateNode") }),
        now && t("market.memoryNow", now),
        t("market.noCapacity"),
      ].filter(Boolean).join(" ") + memoryContractHintNote(deploy, params);
    }
    return apiErrorText(common, error);
  }
  const [model, setModel] = useState(weights.length === 1 ? weights[0].id : 0);
  const [node, setNode] = useState("auto");
  const [nodes, setNodes] = useState<CommunityEvaluation["candidates"]>();
  const [served, setServed] = useState("");
  const [changes, setChanges] = useState<Record<string, string>>({});
  const [review, setReview] = useState<Review>();
  const [accepted, setAccepted] = useState<string[]>([]);
  const [busy, setBusy] = useState<"evaluate" | "create">();
  const [retry, setRetry] = useState(false);
  const [error, setError] = useState("");
  const launching = useRef(false);
  // The running evaluation, always of the draft on screen: changing the draft
  // cancels it, so an answer about older input can never enable Launch.
  const evaluation = useRef<AbortController | undefined>(undefined);
  const active = useRef(true);
  useEffect(() => {
    active.current = true;
    return () => {
      active.current = false;
      evaluation.current?.abort();
      evaluation.current = undefined;
    };
  }, []);
  const fields = fieldsFor(spec.args ?? [], params);
  // Evaluating never locks the form: disabling a field drops the focus and
  // the keys still being typed into it.
  const locked = busy === "create" || retry;
  const ready = review && review.check.risks.every(r => r.level !== "high" || accepted.includes(r.id));

  function invalidate() {
    evaluation.current?.abort();
    evaluation.current = undefined;
    setBusy(undefined);
    setReview(undefined);
    setAccepted([]);
    setError("");
  }

  const evaluateRef = useRef<() => void>(() => {});
  useEffect(() => {
    evaluateRef.current = () => {
      // Evaluate may have been pressed before the timer ran out.
      if (!evaluation.current && !review) void evaluate();
    };
  });
  useEffect(() => {
    if (!embedded || !model) return;
    const timer = window.setTimeout(() => evaluateRef.current(), 450);
    return () => window.clearTimeout(timer);
  }, [embedded, model, node, changes, served]);

  async function evaluate() {
    if (launching.current || retry || !model) return;
    invalidate();
    const quick: Record<string, string | number> = {};
    for (const { param, original } of fields) {
      const value = changes[param.key];
      if (value == null || value === original) continue;
      const numeric = param.type !== "string";
      if (!value.trim() || (numeric && !Number.isFinite(Number(value)))) {
        setError(t("market.invalidField", { flag: param.flag }));
        return;
      }
      quick[param.key] = numeric ? Number(value) : value;
    }
    const body: Draft = {
      ...(stageID ? { stage_id: stageID } : {}),
      template_id: copy.template_id, template_spec_name: spec.name, template_spec_source: spec.source,
      model_id: model, ...(node === "auto" ? { placement_mode: "auto" as const } : { node_uuid: node }),
      ...(served.trim() && { served_name: served.trim() }),
      ...(Object.keys(quick).length && { quick_params: quick }),
    };
    const current = new AbortController();
    evaluation.current = current;
    setBusy("evaluate");
    try {
      const plan = await api.evaluate(body, current.signal);
      if (evaluation.current !== current) return;
      if (node === "auto") setNodes(plan.candidates);
      const check = plan.community_check;
      if (!plan.ok || !check?.token || !sameRelease(copy, check) || check.source !== copy.source ||
        !check.effective_config_sha || !Array.isArray(check.risks)) {
        const detail = plan.errors?.map(e => evaluationError(new APIError(e.code, e.params, e.code, 400), plan)).join(" · ");
        setError(detail || t(plan.ok ? "market.changed" : "market.planBlocked"));
        return;
      }
      const key = Array.from(crypto.getRandomValues(new Uint8Array(16)), b => b.toString(16).padStart(2, "0")).join("");
      setReview({ body, plan, check, key });
    } catch (failure) {
      if (evaluation.current === current) setError(failure instanceof APIError ? evaluationError(failure) : t("market.evaluateFailed"));
    } finally {
      if (evaluation.current === current) {
        evaluation.current = undefined;
        setBusy(undefined);
      }
    }
  }

  async function launch() {
    if (!review || !ready || launching.current) return;
    launching.current = true;
    setSaving(true);
    setBusy("create");
    setError("");
    try {
      const created = await api.createCommunityDeployment(review.body, review.check.token, accepted, review.key);
      if (!Number.isSafeInteger(created.id) || created.id <= 0) throw new Error("Missing deployment ID");
      if (active.current) navigate("/deployments?deployment=" + created.id, { replace: true });
    } catch (failure) {
      if (!active.current) return;
      if (!(failure instanceof APIError) || failure.status >= 500) {
        // The server may have committed. Retry only this immutable request.
        setRetry(true);
        setError(t("market.launchUnknown"));
      } else {
        setRetry(false);
        invalidate();
        setError(failure.message);
      }
    } finally {
      launching.current = false;
      if (active.current) { setSaving(false); setBusy(undefined); }
    }
  }

  return <div className="mx-auto grid w-full min-w-0 max-w-5xl gap-5">
    {!embedded && <CopyIdentity plan={copy} />}
    <DetailList className="template-model-facts grid gap-0 p-0">
      <Fact label={t("market.fields.engine")}>{spec.engine}</Fact>
      <Fact label={t("market.fields.image")}>{spec.image}</Fact>
      <Fact label={t("market.fields.weights")}>{spec.weight_sources.map(source => source.repo_id).join(", ") || "—"}</Fact>
    </DetailList>
    <fieldset disabled={locked} className="grid min-w-0 gap-4">
      <div className="flex flex-wrap items-center justify-between gap-2">
        <h2 className="text-base font-semibold">{t("market.fields.args")}</h2>
        <Button variant="secondary" onClick={() => { invalidate(); setChanges({}); setServed(""); setNode("auto"); }}>{t("market.reset")}</Button>
      </div>
      <p className="text-fg-muted">{t("market.draftOnly")}</p>
      {weights.length === 0 ? <Notice tone="warning" title={t("market.blockers.WEIGHTS_MISSING")} /> :
        <label className="grid min-w-0 items-center gap-2 sm:grid-cols-[16rem_1fr]">
          {t("market.registeredWeight")}
          <Select value={model ? String(model) : ""} disabled={locked} onValueChange={value => { invalidate(); setModel(Number(value)); }}>
            <SelectTrigger placeholder={t("market.selectWeight")} />
            <SelectContent>{weights.map(w => <SelectItem value={String(w.id)} key={w.id}>{[w.source_id || w.name,w.revision,"#" + w.id].filter(Boolean).join(" · ")}</SelectItem>)}</SelectContent>
          </Select>
        </label>}
      <label className="grid min-w-0 items-center gap-2 sm:grid-cols-[16rem_1fr]">
        {t("market.servedName")}
        <Input value={served} placeholder={t("market.defaultName")} onChange={event => { invalidate(); setServed(event.target.value); }} />
      </label>
      {!!nodes?.length && <label className="grid min-w-0 items-center gap-2 sm:grid-cols-[16rem_1fr]">
        {t("market.node")}
        <Select value={node} disabled={locked} onValueChange={value => { invalidate(); setNode(value); }}>
          <SelectTrigger />
          <SelectContent><SelectItem value="auto">{t("flow.auto")}</SelectItem>
            {nodes.map(n => <SelectItem value={n.node_uuid} key={n.node_uuid}>{n.node_name || n.node_uuid}</SelectItem>)}
          </SelectContent>
        </Select>
      </label>}
      {fields.map(({ param, original }) => <label key={param.key} className="grid min-w-0 items-center gap-2 sm:grid-cols-[16rem_1fr]">
        <code className="break-all">{param.flag}</code>
        <Input value={changes[param.key] ?? original} onChange={event => {
          const value = event.target.value;
          invalidate();
          setChanges(current => ({ ...current, [param.key]: value }));
        }} />
      </label>)}
      {!!spec.args?.length && <details>
        <summary className="cursor-pointer text-fg-muted">{t("market.originalArgs")}</summary>
        <pre className="mt-2 whitespace-pre-wrap break-all">{spec.args.join(" ")}</pre>
      </details>}
      <div><Button variant={review ? "secondary" : "primary"} disabled={locked || !model} aria-busy={busy === "evaluate"}
        onClick={() => { if (!evaluation.current) void evaluate(); }}>
        {t(busy === "evaluate" ? "market.evaluating" : review ? "market.reevaluate" : "market.evaluate")}
      </Button></div>
    </fieldset>
    {error && <Notice role="alert" tone="danger" title={error} />}
    {review && <section className="grid min-w-0 gap-4 border-t border-border-subtle pt-5" aria-label={t("market.evaluated")}>
      <h2 className="text-base font-semibold">{t("market.evaluated")}</h2>
      <DetailList className="template-model-facts grid gap-0 p-0">
        <Fact label={t("market.node")}>{review.plan.selected_node?.name || review.plan.selected_node?.uuid || "—"}</Fact>
        <Fact label={t("market.fields.image")}>{review.plan.image}</Fact>
        <Fact label={t("market.effectiveArgs")}><code className="whitespace-pre-wrap break-all">{review.plan.argv?.join(" ")}</code></Fact>
      </DetailList>
      <Risks risks={review.check.risks} accepted={accepted} onAccept={setAccepted} disabled={locked} />
      <p className="text-fg-muted">{t("market.launchHint")}</p>
      <div><Button disabled={!ready || Boolean(busy)} onClick={() => void launch()}>
        {t(busy === "create" ? "market.launching" : retry ? "market.retryLaunch" : "market.launch")}
      </Button></div>
    </section>}
  </div>;
}
