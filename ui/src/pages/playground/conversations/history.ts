import { buildChatBody, userContent } from "../api";
import { assistantText } from "../assistantText";
import type { ChatMessage, CompletionMessage, PlaygroundOperation, StreamOptionDefinition } from "../types";
import type { ConversationColumn } from "./model";

function completedMessages(column: ConversationColumn): ChatMessage[] {
  return column.messages.filter((message) => !message.error && !message.interrupted && !message.streaming);
}

/** The system prompt followed by the completed messages included in the next request. */
export function historyMessages(column: ConversationColumn, turns = completedMessages(column)): CompletionMessage[] {
  const out: CompletionMessage[] = [];
  if (column.parameters.systemPrompt.trim()) out.push({ role: "system", content: column.parameters.systemPrompt.trim() });
  for (const message of turns) {
    out.push({ role: message.role, content: message.role === "user" ? userContent(message.content, message.attachments || []) : assistantText(message.content).content });
  }
  return out;
}

function objectFields(value: unknown): Record<string, unknown> {
  return value && typeof value === "object" && !Array.isArray(value) ? value as Record<string, unknown> : {};
}

/** Build the wire history and its declared per-user kwargs from the same turns. */
export function prepareColumnChat(
  column: ConversationColumn,
  streamOptions: StreamOptionDefinition[],
  operation?: PlaygroundOperation,
  user?: ChatMessage,
) {
  const turns = completedMessages(column);
  if (user) turns.push(user);
  const body = buildChatBody(column.model, historyMessages(column, turns), column.parameters, streamOptions);
  const declaration = operation?.user_turn_kwargs;
  if (!declaration) return { body };
  const defaults = objectFields(operation.request_defaults?.chat_template_kwargs);
  const kwargs = objectFields(body.chat_template_kwargs);
  // The normalized catalog guarantees a string default for every declared field.
  const snapshot = (values: Record<string, unknown>) => Object.fromEntries(declaration.fields.map((field) =>
    [field, typeof values[field] === "string" ? values[field] : defaults[field] as string]));
  const turnKwargs = snapshot(kwargs);
  const history = turns.filter((message) => message.role === "user").map((message) => message === user
    ? turnKwargs : snapshot(objectFields(message.turnKwargs)));
  body.chat_template_kwargs = { ...kwargs, ...turnKwargs, ...(history.length ? { [declaration.list]: history } : {}) };
  return { body, turnKwargs };
}
