import { useMemo, useState } from "react";
import { api, usePolling } from "../../api";

type ProfileQuery = { vendor?: string; pd: boolean; image?: string };

function useProfileQuery(query: ProfileQuery | null) {
  const { data, loading, error } = usePolling(async () => query && ({
    query, items: (await api.engines(query.vendor, query.image, query.pd)).items,
  }), query ? 60000 : 0, [query]);
  // Polling retains the previous answer during a refresh and on failure.
  // Only the current query's successful response may serialize the draft.
  const items = !loading && !error && data?.query === query ? data.items : undefined;
  return { items, loading: loading || (!items && !error), error: loading ? null : error };
}

// Only the vendor dictionary can say whether an engine needs an image lookup.
// Resolve template and automatic images from accepted previews, never from
// individual keystrokes. An edit or clone already has its first image.
export default function useDeployProfiles(
  vendor: string | undefined,
  engine: string,
  pd: boolean,
  initial: Record<string, unknown>,
  readsImages: boolean | undefined,
) {
  const [resolved, setResolved] = useState(() => ({
    vendor: initial.target_vendor, engine: initial.engine, image: String(initial.image ?? ""),
  }));
  const target = useMemo(() => ({ vendor, pd }), [vendor, pd]);
  const base = useProfileQuery(target);
  const depends = base.items?.find(item => item.name === engine)?.image_dependent;
  const image = depends && readsImages && resolved.vendor === vendor && resolved.engine === engine
    ? resolved.image : "";
  const query = useMemo(() => image ? { ...target, image } : null, [target, image]);
  const scoped = useProfileQuery(query);
  // A draft opened from an existing deployment can already contain image
  // parameters. Do not treat pending permissions as the vendor-only answer.
  const profile = depends && readsImages === undefined
    ? { loading: true, items: undefined, error: null }
    : query ? scoped : base;

  return {
    ...profile,
    acceptImage: (ref: string) => {
      if (depends && ref && (ref !== resolved.image || vendor !== resolved.vendor || engine !== resolved.engine))
        setResolved({ vendor, engine, image: ref });
    },
  };
}
