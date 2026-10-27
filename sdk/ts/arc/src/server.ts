// The A2A server a harness runs: the agent card, and A2A JSON-RPC on one endpoint answering the
// v1.0 methods (SendMessage, SendStreamingMessage, GetTask, CancelTask, SubscribeToTask) and the
// v0.3 ones (message/send, message/stream, tasks/get, tasks/cancel, tasks/resubscribe). A
// blocking send answers one message; a stream, or a send that asks not to wait, runs the turn as
// a task kept in the workspace (ARC-14..17, 21). The TypeScript twin of sdk/go/arc's server.go,
// built on the A2A JS SDK (@a2a-js/sdk).

import { randomUUID, timingSafeEqual } from "node:crypto";
import type { Server as HTTPServer } from "node:http";
import express from "express";
import { Role, TaskState, type AgentCard, type AgentSkill, type Message, type Part, type SubscribeToTaskRequest, type Task } from "@a2a-js/sdk";
import {
  AgentEvent, DefaultRequestHandler, STATE_HEADERS_KEY, type AgentExecutor, type ExecutionEventBus, type RequestContext,
  type ServerCallContext,
} from "@a2a-js/sdk/server";
import { UserBuilder, agentCardHandler, jsonRpcHandler } from "@a2a-js/sdk/server/express";
import { holds, type ChatMessage, type Hold } from "./model.ts";
import { type Runtime, SESSION_HEADER } from "./runtime.ts";
import { turnSession } from "./tools.ts";
import { WorkspaceTaskStore, terminal } from "./taskstore.ts";

/** The kinds of Event (ARC v0.3 §5): answer text, or what the agent did on the way. */
export type EventKind = "text" | "thinking" | "tool-use" | "tool-result" | "status" | "log";

/** One step of a turn. */
export interface Event {
  kind: EventKind;
  text?: string;
  data?: Record<string, unknown>;
}

/** One message to the agent: its text, the conversation before it, and the session and context it belongs to. */
export interface Turn {
  prompt: string;
  /** The context's earlier turns (user and assistant messages, oldest first). */
  history: ChatMessage[];
  sessionID: string;
  contextID: string;
  /** The call's request headers, names lower-cased. */
  headers: Record<string, string | string[] | undefined>;
  /** Ends when the turn is cancelled or runs past its timeout: hand it to the model call and every tool call. */
  signal: AbortSignal;
  /**
   * Reports a step as it happens, to a client following the turn's task; a no-op once reply has
   * returned. "text" events are answer text: when a reply emits any, they are the answer
   * streamed, and the reply's text is the whole of it.
   */
  emit(ev: Event): void;
}

/** The agent's answer to a Turn; metadata is carried on the A2A message. */
export interface Reply {
  text: string;
  metadata?: Record<string, unknown>;
}

/** What a harness supplies: its card and how it answers. */
export interface Agent {
  name: string;
  description: string;
  version: string;
  /** The agent's own skills; the SDK adds one per bound tool. */
  skills?: Partial<AgentSkill>[];
  reply(turn: Turn): Promise<Reply | string>;
}

/** How often a running task's guardian holds are checked. */
export const HOLD_POLL_MS = 2000;
const REPLY_MODE_HEADER = "x-arc-reply-mode";
/** The JSON-RPC methods of A2A v1.0 and v0.3: any other is answered -32601 (ARC-7) before the A2A SDK reads its params. */
const METHODS = new Set(["SendMessage", "SendStreamingMessage", "GetTask", "ListTasks", "CancelTask", "SubscribeToTask",
  "CreateTaskPushNotificationConfig", "GetTaskPushNotificationConfig", "ListTaskPushNotificationConfigs",
  "DeleteTaskPushNotificationConfig", "GetExtendedAgentCard", "message/send", "message/stream", "tasks/get", "tasks/cancel",
  "tasks/resubscribe", "tasks/pushNotificationConfig/set", "tasks/pushNotificationConfig/get",
  "tasks/pushNotificationConfig/list", "tasks/pushNotificationConfig/delete", "agent/getAuthenticatedExtendedCard"]);
const HISTORY_CONTEXTS = 1000;
const HISTORY_MESSAGES = 100;

function textPart(text: string): Part {
  return { content: { $case: "text", value: text }, metadata: undefined, filename: "", mediaType: "text/plain" };
}

function dataPart(value: unknown): Part {
  return { content: { $case: "data", value }, metadata: undefined, filename: "", mediaType: "application/json" };
}

function agentMessage(contextId: string, taskId: string, parts: Part[], metadata?: Record<string, unknown>): Message {
  return { messageId: randomUUID(), contextId, taskId, role: Role.ROLE_AGENT, parts, metadata, extensions: [], referenceTaskIds: [] };
}

function skill(s: Partial<AgentSkill>): AgentSkill {
  return { id: "", name: "", description: "", tags: [], examples: [], inputModes: [], outputModes: [], securityRequirements: [], ...s };
}

/** Each contextId's conversation, so a reply sees the turns before it; bounded in contexts and messages. */
class Histories {
  private byContext = new Map<string, ChatMessage[]>();

  get(contextID: string): ChatMessage[] {
    return contextID ? [...(this.byContext.get(contextID) ?? [])] : [];
  }

  add(contextID: string, prompt: string, reply: string): void {
    if (!contextID) return;
    const turns = this.byContext.get(contextID) ?? [];
    this.byContext.delete(contextID); // re-inserted last: the map's order is least recently used first
    turns.push({ role: "user", content: prompt }, { role: "assistant", content: reply });
    this.byContext.set(contextID, turns.slice(-HISTORY_MESSAGES));
    if (this.byContext.size > HISTORY_CONTEXTS) this.byContext.delete(this.byContext.keys().next().value!);
  }
}

class Executor implements AgentExecutor {
  private running = new Map<string, AbortController>();
  private history = new Histories();
  private rt: Runtime;
  private agent: Agent;

  constructor(rt: Runtime, agent: Agent) {
    this.rt = rt;
    this.agent = agent;
  }

  async execute(ctx: RequestContext, bus: ExecutionEventBus): Promise<void> {
    const msg = ctx.userMessage;
    const prompt = msg.parts.map((p) => (p.content?.$case === "text" ? p.content.value : "")).join("");
    const headers = { ...((ctx.context.state.get(STATE_HEADERS_KEY) as Turn["headers"]) ?? {}) };
    const asMessage = headers[REPLY_MODE_HEADER] === "message";
    delete headers[REPLY_MODE_HEADER];
    const session = headers[SESSION_HEADER.toLowerCase()];
    const sessionID = (Array.isArray(session) ? session[0] : session) ?? "";
    const stop = new AbortController();
    const timeout = this.rt.turnTimeoutMs > 0 ? AbortSignal.timeout(this.rt.turnTimeoutMs) : undefined;
    const signal = timeout ? AbortSignal.any([stop.signal, timeout]) : stop.signal;
    const { contextId, taskId } = ctx;
    const turn: Turn = { prompt, history: this.history.get(contextId), sessionID, contextID: contextId, headers, signal, emit: () => {} };

    if (asMessage) {
      const reply = await this.reply(turn, timeout);
      this.history.add(contextId, prompt, reply.text);
      bus.publish(AgentEvent.message(agentMessage(contextId, "", [textPart(reply.text)], reply.metadata)));
      bus.finished();
      return;
    }

    this.running.set(taskId, stop);
    const task: Task = { id: taskId, contextId, status: { state: TaskState.TASK_STATE_SUBMITTED, message: undefined,
      timestamp: new Date().toISOString() }, artifacts: [], history: [msg], metadata: {} };
    bus.publish(AgentEvent.task(task));
    const status = (state: TaskState, message?: Message, metadata?: Record<string, unknown>) =>
      bus.publish(AgentEvent.statusUpdate({ taskId, contextId, status: { state, message, timestamp: new Date().toISOString() }, metadata }));
    status(TaskState.TASK_STATE_WORKING);

    const artifactId = `${taskId}-reply`;
    let seq = 0;
    let streamedText = false;
    let finished = false;
    turn.emit = (ev) => {
      if (finished || stop.signal.aborted) return;
      seq++;
      const meta = { "agentidp.seq": seq, "agentidp.event": ev.kind };
      if (ev.kind === "text") {
        bus.publish(AgentEvent.artifactUpdate({ taskId, contextId, append: streamedText, lastChunk: false, metadata: meta,
          artifact: { artifactId, name: "reply", description: "", parts: [textPart(ev.text ?? "")], metadata: undefined, extensions: [] } }));
        streamedText = true;
        return;
      }
      const parts = [dataPart({ "agentidp.event": { kind: ev.kind, text: ev.text ?? "", data: ev.data ?? {} } })];
      if (ev.text) parts.unshift(textPart(ev.text));
      status(TaskState.TASK_STATE_WORKING, agentMessage(contextId, taskId, parts, meta), meta);
    };
    const watch = sessionID && this.rt.modelBaseURL ? this.watchHolds(sessionID, turn.emit, signal) : undefined;
    try {
      const reply = await this.reply(turn, timeout);
      finished = true;
      if (stop.signal.aborted) return; // cancelled: cancelTask has reported it
      this.history.add(contextId, prompt, reply.text);
      if (!streamedText) {
        bus.publish(AgentEvent.artifactUpdate({ taskId, contextId, append: false, lastChunk: true, metadata: undefined,
          artifact: { artifactId, name: "reply", description: "", parts: [textPart(reply.text)], metadata: undefined, extensions: [] } }));
      }
      status(TaskState.TASK_STATE_COMPLETED, agentMessage(contextId, taskId, [textPart(reply.text)], reply.metadata));
      bus.finished();
    } catch (e) {
      finished = true;
      if (stop.signal.aborted) return;
      status(TaskState.TASK_STATE_FAILED, agentMessage(contextId, taskId, [textPart((e as Error).message)]));
      bus.finished();
    } finally {
      watch?.();
      this.running.delete(taskId);
    }
  }

  /** Stops the task's turn (its signal aborts, so a model call or tool call given it ends too) and reports it canceled. */
  async cancelTask(taskId: string, bus: ExecutionEventBus): Promise<void> {
    this.running.get(taskId)?.abort(new Error("the task was cancelled"));
    this.running.delete(taskId);
    bus.publish(AgentEvent.statusUpdate({ taskId, contextId: "", metadata: undefined,
      status: { state: TaskState.TASK_STATE_CANCELED, message: undefined, timestamp: new Date().toISOString() } }));
    bus.finished();
  }

  /** The agent's reply, a turn that ran out of time named as such. */
  private async reply(turn: Turn, timeout?: AbortSignal): Promise<Reply> {
    try {
      const out = await turnSession.run(turn.sessionID, () => this.agent.reply(turn));
      return typeof out === "string" ? { text: out } : out;
    } catch (e) {
      if (timeout?.aborted) {
        throw new Error(`the turn ran past its ${this.rt.turnTimeoutMs / 1000}s timeout (AGENTIDP_TURN_TIMEOUT_SECONDS)`);
      }
      throw new Error(`agent failed: ${(e as Error).message}`);
    }
  }

  /**
   * Reports, until signal ends, the model calls the guardian holds for the session: a status step
   * when one starts waiting for a person's approval and when it stops. The task stays working:
   * the approval is an approver's to give, not the task's caller's. Answers a function that stops it.
   */
  private watchHolds(sessionID: string, emit: (ev: Event) => void, signal: AbortSignal): () => void {
    let pending = new Map<string, Hold>();
    let stopped = false;
    const data = (h: Hold, phase: string) => ({ "agentidp.approval": { namespace: h.namespace, name: h.name, rule: h.rule,
      reason: h.reason, since: h.since, expiresAt: h.expiresAt, phase } });
    const tick = async () => {
      if (stopped || signal.aborted) return;
      const now = new Map((await holds(this.rt, sessionID, signal)).map((h) => [`${h.namespace}/${h.name}`, h]));
      for (const [key, h] of now) {
        if (!pending.has(key)) emit({ kind: "status", text: `waiting for approval ${key}: ${h.reason}`, data: data(h, "Pending") });
      }
      for (const [key, h] of pending) {
        if (!now.has(key)) emit({ kind: "status", text: `approval ${key} resolved`, data: data(h, "Resolved") });
      }
      pending = now;
      if (!stopped) timer = setTimeout(tick, HOLD_POLL_MS);
    };
    let timer = setTimeout(tick, 0);
    return () => {
      stopped = true;
      clearTimeout(timer);
    };
  }
}

/**
 * Answers a resubscription to a task that has ended with the task as it ended and its final
 * status (ARC-17: a client whose stream broke after the end still learns it), where the A2A JS
 * SDK refuses one. A task still running is the SDK's to stream.
 */
class Handler extends DefaultRequestHandler {
  private tasks: WorkspaceTaskStore;

  constructor(card: AgentCard, tasks: WorkspaceTaskStore, executor: Executor) {
    super(card, tasks, executor);
    this.tasks = tasks;
  }

  override async *resubscribe(params: SubscribeToTaskRequest, context: ServerCallContext) {
    const task = await this.tasks.load(params.id, context);
    if (!task || !terminal(task.status?.state)) {
      yield* super.resubscribe(params, context);
      return;
    }
    yield { payload: { $case: "task" as const, value: task } };
    yield { payload: { $case: "statusUpdate" as const, value: { taskId: task.id, contextId: task.contextId, status: task.status, metadata: undefined } } };
  }
}

/** The agent's card: its own fields, both JSON-RPC versions at the A2A address, a skill per bound tool. */
async function card(rt: Runtime, agent: Agent): Promise<AgentCard> {
  const skills = (agent.skills ?? []).map(skill);
  for (const t of await rt.boundTools(AbortSignal.timeout(3000))) {
    skills.push(skill({ id: `tool-${t.binding}-${t.name}`, name: t.name, description: t.description, tags: ["tool", t.binding] }));
  }
  const iface = (protocolVersion: string) => ({ url: rt.a2aURL, protocolBinding: "JSONRPC", tenant: "", protocolVersion });
  return {
    name: agent.name, description: agent.description, version: agent.version, provider: undefined,
    supportedInterfaces: [iface("1.0"), iface("0.3")],
    capabilities: { streaming: true, extensions: [] },
    securitySchemes: rt.inboundToken ? { bearer: { scheme: { $case: "httpAuthSecurityScheme", value: { description: "", scheme: "Bearer", bearerFormat: "" } } } } : {},
    securityRequirements: rt.inboundToken ? [{ schemes: { bearer: { list: [] } } }] : [],
    defaultInputModes: ["text"], defaultOutputModes: ["text"], skills, signatures: [],
  };
}

function bearerMatches(header: string | undefined, token: string): boolean {
  const got = Buffer.from(header?.startsWith("Bearer ") ? header.slice(7) : "");
  const want = Buffer.from(token);
  return got.length === want.length && timingSafeEqual(got, want);
}

/** The express app serving agent over rt; add routes of the harness's own to it before listening. */
export async function createApp(rt: Runtime, agent: Agent): Promise<express.Express> {
  const handler = new Handler(await card(rt, agent), new WorkspaceTaskStore(rt.workspace), new Executor(rt, agent));
  const app = express();
  // Not cached: the card lists the bound tools, which a task can add to.
  const cardHandler = agentCardHandler({ agentCardProvider: () => card(rt, agent), legacyCompat: { enabled: true }, cache: { maxAge: 0 } });
  app.use("/.well-known/agent-card.json", cardHandler);
  app.use("/readyz", cardHandler); // ready is "can serve the card"; it never calls the model
  app.get("/healthz", (_req, res) => void res.send("ok"));
  app.post("/", express.json({ limit: "8mb" }), (req, res, next) => {
    if (rt.inboundToken && !bearerMatches(req.header("authorization"), rt.inboundToken)) {
      res.status(401).json({ jsonrpc: "2.0", id: req.body?.id ?? null, error: { code: -32001, message: "unauthorized" } });
      return;
    }
    const method = String(req.body?.method ?? "");
    if (typeof req.body?.method === "string" && !METHODS.has(method)) {
      res.json({ jsonrpc: "2.0", id: req.body.id ?? null, error: { code: -32601, message: `method not found: ${method}` } });
      return;
    }
    // One endpoint, both versions: a v0.3 method has a "/" (message/send, tasks/get, ...).
    const legacy = method.includes("/");
    req.headers["a2a-version"] = legacy ? "0.3" : "1.0";
    // A blocking send answers one message; the reply mode is the request's own, never the caller's header.
    delete req.headers[REPLY_MODE_HEADER];
    const config = req.body?.params?.configuration ?? {};
    const blocking = legacy ? method === "message/send" && config.blocking !== false
      : method === "SendMessage" && config.returnImmediately !== true;
    if (blocking) req.headers[REPLY_MODE_HEADER] = "message";
    next();
  }, jsonRpcHandler({ requestHandler: handler, userBuilder: UserBuilder.noAuthentication, legacyCompat: { enabled: true } }));
  // A body that is not JSON is a JSON-RPC parse error (ARC-8).
  app.use((err: Error & { type?: string }, _req: express.Request, res: express.Response, next: express.NextFunction) => {
    if (err.type !== "entity.parse.failed") return next(err);
    res.status(200).json({ jsonrpc: "2.0", id: null, error: { code: -32700, message: "parse error" } });
  });
  return app;
}

/** Serves agent over rt (Runtime.fromEnv) on ARC_PORT (default 8080) until the process ends. */
export async function serve(rt: Runtime, agent: Agent): Promise<HTTPServer> {
  const app = await createApp(rt, agent);
  const port = Number(process.env.ARC_PORT || 8080);
  return new Promise((resolve) => {
    const server = app.listen(port, () => {
      console.log(`${agent.name}: listening on :${port} (model '${rt.modelName}' at '${rt.modelBaseURL}', ${rt.tools.length} tool binding(s))`);
      resolve(server);
    });
    // No deadline of the server's own: a turn ends with its timeout or its cancel (ARC-16).
    server.requestTimeout = 0;
    server.headersTimeout = 60_000;
  });
}
