import fs from "node:fs";

// The server's route action table as its Go source declares it: the core
// routes in internal/server/api/route_actions_table.go and the /v1 batch
// routes in internal/server/batch/v1.go, with each action's name and level
// from internal/server/auth/action_vocabulary.go. Tests read the code, not
// the API reference make api-docs writes from it.
export type RouteAction = { method: string; path: string; action: string; level: "member" | "admin" };

const source = (path: string) => fs.readFileSync(new URL(`../../../${path}`, import.meta.url), "utf8");

function serverActionVocabulary() {
  return [...source("internal/server/auth/action_vocabulary.go")
    .matchAll(/^\t(Action\w+):\s+\{"([a-z_]+\.[a-z_]+)", Scope\w+, (LevelMember|LevelAdmin)\}/gm)]
    .map(([, key, action, level]) => ({ key, action, level: level === "LevelMember" ? "member" as const : "admin" as const }));
}

export function serverActionsForLevel(level: "member" | "admin"): string[] {
  return serverActionVocabulary().filter((entry) => entry.level === level).map((entry) => entry.action);
}

export function serverRouteActions(): RouteAction[] {
  const vocabulary = new Map(serverActionVocabulary().map(({ key, action, level }) => [key, { action, level }]));
  return ["internal/server/api/route_actions_table.go", "internal/server/batch/v1.go"].flatMap((file) =>
    [...source(file).matchAll(/^\t"(GET|POST|PUT|PATCH|DELETE) ([^"]+)":\s+auth\.(Action\w+),/gm)].map((m) => {
      const def = vocabulary.get(m[3]);
      if (!def) throw new Error(`${file}: ${m[1]} ${m[2]} names ${m[3]}, which the vocabulary does not declare`);
      return { method: m[1], path: m[2], ...def };
    }));
}
