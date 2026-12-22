import { getJSON, type List } from "../http";
import type { EngineProfile, RoutingPolicyOption } from "../engines";

export const enginesApi = {
  engines: (targetVendor?: string, image?: string, pd = false) => {
    const query = new URLSearchParams();
    if (targetVendor) query.set("target_vendor", targetVendor);
    if (targetVendor && image) {
      query.set("image", image);
      if (pd) query.set("pd", "true");
    }
    return getJSON<List<EngineProfile>>(`/api/v1/engines${query.size ? `?${query}` : ""}`);
  },
  routingPolicies: () => getJSON<List<RoutingPolicyOption>>("/api/v1/routing-policies"),
};
