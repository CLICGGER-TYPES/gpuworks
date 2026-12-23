import { Component, lazy, Suspense, useState, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import CopyButton from "../../components/CopyButton";
import { Button } from "../../components/ui/button";
import { cn } from "../../lib/utils";

const Editor = lazy(() => import("./codeViewerEditor"));

// CodeMirror measures text through Range. Without that (test runners,
// restricted embedders) the plain block below stays in place.
const editorSupported = typeof Range !== "undefined" && typeof Range.prototype.getClientRects === "function";

interface CodeViewerProps {
  /** The displayed file name, or the language of a fenced block. */
  name: string;
  text: string;
  /** Accessible name of the code itself. */
  label?: string;
  /** JSON is read as YAML, which contains it. */
  yaml?: boolean;
  /** Show the name, a wrap switch and a copy button above the code. */
  toolbar?: boolean;
  lineNumbers?: boolean;
  /** Whether long lines wrap at first. */
  wrap?: boolean;
  className?: string;
}

/** CodeViewer shows read-only code. The plain text is there before, and without, the highlighter. */
export function CodeViewer({ name, text, label = name, yaml = false, toolbar = true, lineNumbers = true, wrap: initialWrap = false, className }: CodeViewerProps) {
  const { t } = useTranslation("inferenceTemplates");
  const [wrap, setWrap] = useState(initialWrap);
  const plain = <pre aria-label={label} tabIndex={0}
    className={cn("m-0 overflow-x-auto px-3 py-2", wrap ? "whitespace-pre-wrap [overflow-wrap:anywhere]" : "whitespace-pre")}>{text}</pre>;
  return <div data-slot="code-viewer" className={cn("min-w-0 overflow-hidden rounded-xl border border-border bg-surface-floating", className)}>
    {toolbar && <div data-slot="code-viewer-toolbar" className="flex min-h-control-lg items-center gap-2 border-b border-border px-3 text-label text-fg-muted">
      <bdi title={name} className="min-w-0 flex-1 truncate">{name}</bdi>
      <Button size="xs" variant="ghost" active={wrap} aria-pressed={wrap} onClick={() => setWrap(value => !value)}>{t("releaseReview.wrap")}</Button>
      <CopyButton size="xs" text={text} label={t("common:copy.code")} manualTitle={t("flow.copyError")} />
    </div>}
    {editorSupported ? <PlainOnFailure plain={plain}>
      <Suspense fallback={plain}>
        <Editor text={text} label={label} yaml={yaml} lineNumbers={lineNumbers} wrap={wrap} />
      </Suspense>
    </PlainOnFailure> : plain}
  </div>;
}

/** Highlighting is optional: when its chunk cannot be loaded the code is still readable. */
class PlainOnFailure extends Component<{ plain: ReactNode; children: ReactNode }, { failed: boolean }> {
  state = { failed: false };
  static getDerivedStateFromError() { return { failed: true }; }
  render() { return this.state.failed ? this.props.plain : this.props.children; }
}
