import { useMemo } from "react";
import CodeMirror from "@uiw/react-codemirror";
import { yaml as yamlLanguage } from "@codemirror/lang-yaml";
import { HighlightStyle, syntaxHighlighting } from "@codemirror/language";
import { EditorView } from "@codemirror/view";
import { tags } from "@lezer/highlight";

// Every colour is a theme variable, so switching the console's theme needs no
// second editor theme and no re-render.
const theme = EditorView.theme({
  "&": { color: "var(--fg-default)", backgroundColor: "transparent", fontSize: "var(--font-size-body)" },
  "&.cm-focused": { outline: "2px solid var(--focus-ring)", outlineOffset: "-2px" },
  ".cm-scroller": { fontFamily: "ui-monospace, SFMono-Regular, Menlo, Monaco, Consolas, monospace", lineHeight: "var(--line-height-code)" },
  ".cm-gutters": { color: "var(--fg-muted)", backgroundColor: "transparent", borderRight: "1px solid var(--border-subtle)" },
  ".cm-panels": { color: "var(--fg-default)", backgroundColor: "var(--surface-raised)" },
});

const highlighting = syntaxHighlighting(HighlightStyle.define([
  { tag: tags.propertyName, color: "var(--fg-brand)" },
  { tag: tags.string, color: "var(--fg-success)" },
  { tag: [tags.keyword, tags.typeName, tags.labelName], color: "var(--fg-warning)" },
  { tag: [tags.comment, tags.meta], color: "var(--fg-muted)" },
]));

const setup = {
  foldGutter: false, highlightActiveLine: false, highlightActiveLineGutter: false, history: false,
  autocompletion: false, closeBrackets: false, dropCursor: false,
  // Keep the browser's own selection, which already follows the theme.
  drawSelection: false,
};

interface CodeViewerEditorProps {
  text: string;
  label: string;
  yaml: boolean;
  lineNumbers: boolean;
  wrap: boolean;
}

/** The CodeMirror half of CodeViewer, loaded only when code is shown. */
export default function CodeViewerEditor({ text, label, yaml, lineNumbers, wrap }: CodeViewerEditorProps) {
  const extensions = useMemo(() => [
    theme, highlighting,
    // Not editable, so the browser does not make it a tab stop by itself:
    // keyboard users need one to scroll and select.
    EditorView.contentAttributes.of({ "aria-label": label, tabindex: "0" }),
    ...(yaml ? [yamlLanguage()] : []),
    ...(wrap ? [EditorView.lineWrapping] : []),
  ], [label, yaml, wrap]);
  const basicSetup = useMemo(() => ({ ...setup, lineNumbers }), [lineNumbers]);
  return <CodeMirror value={text} readOnly editable={false} indentWithTab={false} theme="none"
    basicSetup={basicSetup} extensions={extensions} />;
}
