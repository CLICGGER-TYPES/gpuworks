import { useState } from "react";
import { useTranslation } from "react-i18next";
import { message } from "../ui-kit/feedback";
import { api, type DeploymentListItem } from "../api";
import { apiErrorText } from "../apiError";
import { getDefaultAddress } from "../extensions/featureAccess";
import type { useCopy } from "../components/CopyButton";

type Copy = ReturnType<typeof useCopy>[0];

/**
 * useCopyDeploymentExample copies the curl command that calls a deployment,
 * as the server builds it (GET /deployments/{id}/example) from the operation
 * the deployment's model declares first, addressed at the origin this
 * console is served from. It returns the deployment whose command is being
 * fetched, for its button's loading state, and the copy action.
 */
export function useCopyDeploymentExample(copy: Copy): [number | null, (dep: Pick<DeploymentListItem, "id">) => Promise<void>] {
  const { t } = useTranslation("deployments");
  const { t: tCommon } = useTranslation("common");
  const [fetching, setFetching] = useState<number | null>(null);
  const copyExample = async (dep: Pick<DeploymentListItem, "id">) => {
    setFetching(dep.id);
    try {
      const example = await api.deploymentExample(dep.id, getDefaultAddress("gateway"));
      await copy(example.curl, { success: t("page.curlCopied") });
    } catch (error) {
      message.error(t("page.curlFailed", { detail: apiErrorText(tCommon, error) }));
    } finally {
      setFetching(null);
    }
  };
  return [fetching, copyExample];
}
