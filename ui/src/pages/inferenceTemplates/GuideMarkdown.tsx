import { Children, createContext, isValidElement, useContext, useId, useMemo, type ReactNode } from "react";
import { useTranslation } from "react-i18next";
import ReactMarkdown, { type Components } from "react-markdown";
import remarkBreaks from "remark-breaks";
import remarkGfm from "remark-gfm";
import { codeBlockInfo } from "../../components/CodeBlock";
import { Checkbox } from "../../components/ui/checkbox";
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from "../../components/ui/table";
import { cn } from "../../lib/utils";
import { CodeViewer } from "./CodeViewer";

const TaskLabel = createContext("");

function taskText(children: ReactNode): string {
  return Children.toArray(children).map(child => typeof child === "string" || typeof child === "number" ? String(child) :
    isValidElement<{ children?: ReactNode }>(child) ? taskText(child.props.children) : "").join("").trim();
}

function TaskCheckbox({ checked }: { checked?: boolean }) {
  const label = useContext(TaskLabel);
  return <span className="mr-2 inline-flex align-middle"><Checkbox checked={Boolean(checked)} readOnly tabIndex={-1} aria-label={label || undefined} /></span>;
}

// Styled after Zeron's Markdown component (theme/zeron/LICENSE). The renderers
// are module-level so a re-render never remounts the code blocks.
const elements: Components = {
  h1: ({ children, id }) => <h1 id={id} className="mt-8 mb-3 text-heading font-semibold first:mt-0">{children}</h1>,
  h3: ({ children }) => <h3 className="mt-5 mb-2 text-body font-semibold first:mt-0">{children}</h3>,
  h4: ({ children }) => <h4 className="mt-4 mb-2 text-body font-medium first:mt-0">{children}</h4>,
  h5: ({ children }) => <h5 className="mt-4 mb-2 text-label font-semibold first:mt-0">{children}</h5>,
  h6: ({ children }) => <h6 className="mt-4 mb-2 text-label font-medium text-fg-muted first:mt-0">{children}</h6>,
  p: ({ children }) => <p className="my-3 first:mt-0 last:mb-0">{children}</p>,
  strong: ({ children }) => <strong className="font-semibold text-fg-default">{children}</strong>,
  ul: ({ children, className }) => <ul className={cn("my-3 list-disc space-y-1 pl-5 marker:text-fg-muted first:mt-0 last:mb-0", className?.includes("contains-task-list") && "list-none pl-0")}>{children}</ul>,
  ol: ({ children, start }) => <ol start={start} className="my-3 list-decimal space-y-1 pl-5 marker:text-fg-muted first:mt-0 last:mb-0">{children}</ol>,
  li: ({ children, className, id }) => {
    const task = className?.includes("task-list-item");
    const item = <li id={id} className={cn("pl-1 [&>p]:my-1 [&>ul]:my-1 [&>ol]:my-1", task && "list-none pl-0")}>{children}</li>;
    return task ? <TaskLabel.Provider value={taskText(children)}>{item}</TaskLabel.Provider> : item;
  },
  input: TaskCheckbox,
  blockquote: ({ children }) => <blockquote className="my-4 border-l-2 border-border pl-4 text-fg-muted first:mt-0 last:mb-0">{children}</blockquote>,
  hr: () => <hr className="my-6 border-0 border-t-hairline border-border" />,
  table: ({ children }) => <Table variant="bordered" size="md" containerClassName="my-4 w-full min-w-0">{children}</Table>,
  thead: ({ children }) => <TableHeader>{children}</TableHeader>,
  tbody: ({ children }) => <TableBody>{children}</TableBody>,
  tr: ({ children }) => <TableRow>{children}</TableRow>,
  th: ({ children, style }) => <TableHead style={style}>{children}</TableHead>,
  td: ({ children, style }) => <TableCell style={style}>{children}</TableCell>,
  code: ({ children }) => <code className="rounded bg-surface-raised px-1 py-0.5 font-mono text-label text-fg-default">{children}</code>,
  pre: ({ node, children }) => {
    const block = codeBlockInfo(node);
    return block ? <CodeViewer className="my-4" name={block.language || "text"} text={block.code}
      yaml={/^(ya?ml|json)$/.test(block.language)} /> : <pre>{children}</pre>;
  },
  // A publisher's guide must not make requests from the cluster console on load.
  img: ({ alt }) => <>{alt}</>,
};

const linkClass = "text-fg-brand underline";

/** GuideMarkdown renders a publisher's guide. Raw HTML stays text, and only web and in-page links are links. */
export default function GuideMarkdown({ text }: { text: string }) {
  const { t } = useTranslation("inferenceTemplates");
  // Two guides on one page must not share their footnote ids.
  const prefix = `guide-${useId().replace(/[^a-zA-Z0-9_-]/g, "")}-`;
  const components = useMemo<Components>(() => {
    const scoped = (id?: string) => id === "footnote-label" ? prefix + id : id;
    return {
      ...elements,
      h2: ({ children, id }) => <h2 id={scoped(id)} className="mt-6 mb-3 text-title font-semibold first:mt-0">{children}</h2>,
      a: ({ href, children, id, "aria-label": label, "aria-describedby": describedBy }) => {
        if (href?.startsWith("#")) return <a href={href} id={id} aria-label={label} aria-describedby={scoped(describedBy)} className={linkClass}>{children}</a>;
        return href && /^https?:\/\//i.test(href)
          ? <a href={href} target="_blank" rel="noreferrer" className={linkClass}>{children}</a>
          : <>{children}</>;
      },
    };
  }, [prefix]);
  return <div data-slot="markdown" className="w-full min-w-0 max-w-full whitespace-normal break-words text-body text-fg-default [&_th]:whitespace-nowrap [&_td]:whitespace-nowrap">
    <ReactMarkdown remarkPlugins={[remarkGfm, remarkBreaks]} components={components}
      remarkRehypeOptions={{ clobberPrefix: prefix, footnoteLabel: t("releaseReview.footnotes"), footnoteBackLabel: t("releaseReview.backToText") }}>
      {text}
    </ReactMarkdown>
  </div>;
}
