import { createContext, useContext, type ReactNode } from "react";
import { createPortal } from "react-dom";

/**
 * SettingsActionsSlot is the end of the settings page's category title row,
 * where a category's page-wide actions go. The settings page provides it.
 */
export const SettingsActionsSlot = createContext<HTMLElement | null>(null);

/**
 * SettingsActions shows a settings category's page-wide actions (import,
 * save) in the category's title row. Outside the settings page it shows
 * them where it is rendered.
 */
export function SettingsActions({ children }: { children: ReactNode }) {
  const slot = useContext(SettingsActionsSlot);
  if (slot) return createPortal(children, slot);
  return <div className="flex flex-wrap items-center justify-end gap-2">{children}</div>;
}
