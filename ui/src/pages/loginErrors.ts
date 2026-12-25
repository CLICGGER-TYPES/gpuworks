import type { TFunction } from "i18next";

/** The code of a JSON error answer; "" when the body is not one. */
export async function responseCode(res: Response): Promise<string> {
  try {
    const body = (await res.json()) as { code?: unknown };
    return typeof body.code === "string" ? body.code : "";
  } catch {
    return "";
  }
}

/** What a 429 of a sign-in request says: the wait the server named, or the general text. */
export function throttledText(t: TFunction<"auth">, res: Response): string {
  const retryAfter = res.headers.get("Retry-After") ?? "";
  const seconds = /^\d+$/.test(retryAfter) ? Number(retryAfter) : 0;
  return Number.isSafeInteger(seconds) && seconds > 0
    ? t("throttledRetry", { seconds })
    : t("apiError.LOGIN_THROTTLED", { ns: "common" });
}
