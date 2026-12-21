import { lazy, Suspense, useState } from "react";
import { useCopy } from "../../components/CopyButton";
import { useTranslation } from "react-i18next";
import type { MarkdownComponents } from "../../components/ui/markdown";
import { Spinner } from "../../ui-kit/Spinner";

// Load the syntax highlighter only when a release actually needs it.
const CodeBlock = lazy(() => import("../../components/ui/code-block").then(m => ({ default: m.CodeBlock })));
const Markdown = lazy(() => import("../../components/ui/markdown").then(m => ({ default: m.Markdown })));

function useCodeMessages() {
  const { t } = useTranslation("inferenceTemplates");
  return {
    copy: t("common:copy.code"),
    copied: t("common:copy.copied"),
    copyFailed: t("releaseReview.copyFailed"),
    wrap: t("releaseReview.wrap"),
    scroll: t("releaseReview.scroll"),
    highlightLoading: t("releaseReview.highlightLoading"),
    highlightFailed: t("releaseReview.highlightFailed"),
    highlightRetry: t("flat.retry"),
  };
}

export function YamlPreview({ text }: { text: string }) {
  const { t } = useTranslation("inferenceTemplates");
  const messages = useCodeMessages();
  const [copy, holder] = useCopy();
  const [fallbackCopied, setFallbackCopied] = useState(false);
  // The default toolbar only tries the Clipboard API. Keep the console's
  // selection fallback for HTTP, including its manual-copy dialog.
  return <>
    {holder}
    <Suspense fallback={<Spinner label={t("flow.loading")} />}>
      <CodeBlock file={{ name: "model.yaml", contents: text }}
        messages={fallbackCopied ? { ...messages, copyFailed: messages.copied } : messages}
        onCopyError={() => void copy(text, { manualTitle: t("flow.copyError") }).then(setFallbackCopied)} />
    </Suspense>
  </>;
}

export function ReleaseCode({ field, text }: { field: "args" | "pre_start_script"; text: string }) {
  const { t } = useTranslation("inferenceTemplates");
  return <Suspense fallback={<Spinner label={t("flow.loading")} />}>
    <CodeBlock className="max-h-[min(45dvh,360px)] w-full min-w-0 overflow-auto rounded-none border-0 bg-transparent"
      toolbar={false}
      file={{ name: field === "args" ? "args.json" : "pre_start.sh", contents: text }}
      options={{ disableFileHeader: true, disableLineNumbers: true, overflow: "wrap" }} />
  </Suspense>;
}

// A publisher's guide must not make requests from the cluster console on load.
const guideComponents: MarkdownComponents = {
  img: ({ alt }) => <>{alt}</>,
  a: ({ href, children, id, "aria-label": label }) => {
    if (href?.startsWith("#")) return <a href={href} id={id} aria-label={label} className="text-fg-brand underline">{children}</a>;
    return href && /^https?:\/\//i.test(href)
      ? <a href={href} target="_blank" rel="noreferrer" className="text-fg-brand underline">{children}</a>
      : <>{children}</>;
  },
};

export function ReleaseGuide({ text }: { text: string }) {
  const { t } = useTranslation("inferenceTemplates");
  const messages = useCodeMessages();
  return <Suspense fallback={<Spinner label={t("flow.loading")} />}>
    <Markdown className="min-w-0 [&_th]:whitespace-nowrap [&_td]:whitespace-nowrap" text={text} components={guideComponents} codeMessages={messages}
      footnoteLabel={t("releaseReview.footnotes")} footnoteBackLabel={t("releaseReview.backToText")} />
  </Suspense>;
}
