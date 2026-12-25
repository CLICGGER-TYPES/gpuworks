import { Children, type ReactNode } from "react";

/**
 * SettingsSection is one block of a settings category: a title band with the
 * block's own actions, over its fields (settingsLayout.css). A group is a
 * set of fields inside a block: a smaller title, no box of its own, unless
 * the block is the whole category (the category then has no box, and its
 * groups take one). A section without children is its title band alone.
 * With headingId (or aria-label) the section is a named region.
 */
export default function SettingsSection({ id, title, extra, group, className, classNames, headingId, "aria-label": label, children }: {
  id?: string;
  headingId?: string;
  "aria-label"?: string;
  title: ReactNode;
  extra?: ReactNode;
  group?: boolean;
  className?: string;
  classNames?: { header?: string; body?: string };
  children?: ReactNode;
}) {
  const Heading = group ? "h4" : "h3";
  return (
    <section id={id} className={["settings-section", className].filter(Boolean).join(" ")} data-group={group || undefined}
      aria-label={label} aria-labelledby={label ? undefined : headingId}>
      <header className={["settings-section-head", classNames?.header].filter(Boolean).join(" ")}>
        <Heading id={headingId} className="settings-section-title">{title}</Heading>
        {extra != null && extra !== false && <div className="settings-section-extra">{extra}</div>}
      </header>
      {Children.toArray(children).length > 0 && <div className={["settings-section-body", classNames?.body].filter(Boolean).join(" ")}>{children}</div>}
    </section>
  );
}
