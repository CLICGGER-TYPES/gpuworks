import { useState } from "react";
import { Link } from "react-router-dom";
import { useTranslation } from "react-i18next";
import { Tabs, TabsList, TabItem, TabPanel } from "../../components/ui/tabs";
import { SideDrawer } from "../../ui-kit/SideDrawer";
import CopyButton from "../../components/CopyButton";
import { ConsoleIcon } from "../../ui-kit/consoleIcons";
import { useDefaultAddress } from "../../extensions/featureAccess";

export function batchAPISteps(gateway: string): { key: string; code: string }[] {
  return [
    {
      key: "upload",
      code: `curl ${gateway}/v1/files \\
  -H "Authorization: Bearer <key>" \\
  -F purpose=batch -F file=@requests.jsonl`,
    },
    {
      key: "create",
      code: `curl ${gateway}/v1/batches \\
  -H "Authorization: Bearer <key>" -H "Content-Type: application/json" \\
  -d '{"input_file_id":"<file id>","endpoint":"/v1/chat/completions","completion_window":"24h"}'`,
    },
    {
      key: "poll",
      code: `curl ${gateway}/v1/batches/<batch id> -H "Authorization: Bearer <key>"`,
    },
    {
      key: "download",
      code: `curl ${gateway}/v1/files/<output_file_id>/content -H "Authorization: Bearer <key>" -o results.jsonl`,
    },
    {
      key: "sdk",
      code: `from openai import OpenAI
client = OpenAI(base_url="${gateway}/v1", api_key="<key>")
f = client.files.create(file=open("requests.jsonl", "rb"), purpose="batch")
b = client.batches.create(input_file_id=f.id, endpoint="/v1/chat/completions", completion_window="24h")
print(client.batches.retrieve(b.id).status)`,
    },
  ];
}

export default function BatchAPIUsage({ open, onClose }: { open: boolean; onClose: () => void }) {
  const { t } = useTranslation("batches");
  const [tab, setTab] = useState("curl");
  const gateway = useDefaultAddress("gateway");
  const steps = batchAPISteps(gateway);
  const renderStep = (step: { key: string; code: string }) => (
    <section key={step.key} className="batch-api-step" aria-label={t(`api.steps.${step.key}`)}>
      <div className="batch-api-step-heading">
        <h3>{t(`api.steps.${step.key}`)}</h3>
        <CopyButton text={step.code} label={t("api.copy", { step: t(`api.steps.${step.key}`) })} />
      </div>
      <pre className="code-block">{step.code}</pre>
    </section>
  );
  return <SideDrawer open={open} onClose={onClose} title={t("api.drawerTitle")}>
    <div className="batch-api-intro">
      <p className="text-fg-muted">{t("api.summary")}</p>
      <Link to="/apikeys" onClick={onClose} className="inline-flex items-center gap-1">{t("api.tokenLink")}<ConsoleIcon.external size={14} aria-hidden /></Link>
    </div>
    <Tabs value={tab} onValueChange={setTab} variant="underline" color="brand">
      <TabsList aria-label={t("api.examples")}>
        <TabItem value="curl" label="cURL" />
        <TabItem value="python" label="Python SDK" />
      </TabsList>
      <TabPanel value="curl"><div className="batch-api-drawer-steps">{steps.filter(step => step.key !== "sdk").map(renderStep)}</div></TabPanel>
      <TabPanel value="python"><div className="batch-api-drawer-steps">{steps.filter(step => step.key === "sdk").map(renderStep)}</div></TabPanel>
    </Tabs>
  </SideDrawer>;
}
