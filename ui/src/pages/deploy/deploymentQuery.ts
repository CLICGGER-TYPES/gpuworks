// deploymentQuery reads the URL scheme a deploy link carries: which template,
// spec and model the link names, and whether it opens an existing deployment
// to edit (edit=<id>, with focus=<field>[,<field>] naming the controls to
// bring into view) or to clone and modify (from=<id>).
export function deploymentQuery(search: string) {
  const query = new URLSearchParams(search);
  const positiveID = (key: string) => {
    const value = Number(query.get(key));
    return Number.isInteger(value) && value > 0 ? value : undefined;
  };
  // Community configuration takes precedence over editor parameters.
  const communityQuery = query.has("copy_id") || query.has("release_id") ? query : undefined;
  const queryEditID = communityQuery ? undefined : positiveID("edit");
  return {
    communityQuery,
    queryTemplateID: positiveID("template"),
    querySpecName: query.get("spec") || undefined,
    querySpecSource: query.get("spec_source") || undefined,
    queryModelID: positiveID("model"),
    queryEditID,
    // An edit link wins over a clone link.
    queryFromID: communityQuery || queryEditID ? undefined : positiveID("from"),
    queryFocus: (query.get("focus") || "")
      .split(",")
      .map((field) => field.trim())
      .filter(Boolean),
  };
}
