import assert from "node:assert/strict";
import { test } from "node:test";
import { hasOperation, inputModalitiesOf, operationTypesOf, OTHER_TEMPLATE_TYPE, specMatchesTemplateModelType } from "../src/modelInference.ts";

test("model inference presentation derives only from declared operations and input types", () => {
  const operations = operationTypesOf([{ type: "openai.chat" }, { type: "openai.chat" }, { type: "openai.embeddings" }] as never);
  assert.deepEqual(operations, ["openai.chat", "openai.embeddings"]);
  assert.equal(hasOperation(operations.map((type) => ({ type })) as never, "openai.chat"), true);
  assert.equal(hasOperation(operations.map((type) => ({ type })) as never, "openai.image.generate"), false);
  assert.deepEqual(inputModalitiesOf([" IMAGE ", "text", "image", "unknown"]), ["image", "text"]);
});

test("empty operations and input types stay empty instead of falling back to chat or text", () => {
  assert.deepEqual(operationTypesOf([]), []);
  assert.deepEqual(inputModalitiesOf([]), []);
  assert.equal(hasOperation(undefined, "openai.chat"), false);
});

test("other template model type matches specs with custom routes and no standard operations", () => {
  const routeOnly = { operations: [], routes: [{ name: "detect", path: "/detect", methods: ["POST"] }] };
  const chatWithRoutes = { operations: [{ type: "openai.chat" }] as never, routes: [{ name: "extra", path: "/extra", methods: ["POST"] }] };
  const empty = { operations: [] };

  assert.equal(specMatchesTemplateModelType(routeOnly, OTHER_TEMPLATE_TYPE), true);
  assert.equal(specMatchesTemplateModelType(routeOnly, "openai.chat"), false);
  assert.equal(specMatchesTemplateModelType(chatWithRoutes, OTHER_TEMPLATE_TYPE), false);
  assert.equal(specMatchesTemplateModelType(chatWithRoutes, "openai.chat"), true);
  assert.equal(specMatchesTemplateModelType(empty, OTHER_TEMPLATE_TYPE), false);
  assert.equal(specMatchesTemplateModelType(undefined, OTHER_TEMPLATE_TYPE), false);
});
