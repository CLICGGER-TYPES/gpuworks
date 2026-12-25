import { useTranslation } from "react-i18next";

/**
 * The localized name of a second-factor method. The ids are the server's; this
 * only translates the ones it has a name for and shows any other id as it is.
 */
export function useMFAMethodName(): (method: string) => string {
  const { t } = useTranslation("auth");
  return (method) => t(`mfa.methods.${method}`, { defaultValue: method });
}

/** The times the server sends, in the reader's locale. */
export function formatMFATime(value: string, language: string): string {
  const date = new Date(value);
  return Number.isNaN(date.getTime()) ? value : date.toLocaleString(language);
}
