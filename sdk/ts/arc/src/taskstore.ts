// The task store the A2A request handler keeps its tasks in (contract 0.3, §3a). With a
// workspace, each task is also a JSON file under <workspace>/.arc/tasks, so a task outlives the
// process: a hibernated session resumes with its finished tasks still answerable, and a task the
// process was running when it stopped is failed on the way back, saying why. A workspace it
// cannot write costs durability, never a turn. Memory is bounded at KEEP_TASKS. The TypeScript
// twin of sdk/go/arc's taskstore.go.

import * as fs from "node:fs";
import * as path from "node:path";
import { randomUUID } from "node:crypto";
import { Role, TaskState, type ListTasksRequest, type ListTasksResponse, type Task } from "@a2a-js/sdk";
import type { ServerCallContext, TaskStore } from "@a2a-js/sdk/server";

/** Past this many tasks, the oldest finished ones are forgotten (and their files). */
export const KEEP_TASKS = 1000;

const TERMINAL = new Set([TaskState.TASK_STATE_COMPLETED, TaskState.TASK_STATE_FAILED, TaskState.TASK_STATE_CANCELED,
  TaskState.TASK_STATE_REJECTED]);

export function terminal(state: TaskState | undefined): boolean {
  return state !== undefined && TERMINAL.has(state);
}

interface Stored {
  task: Task;
  updated: number;
}

export class WorkspaceTaskStore implements TaskStore {
  private byID = new Map<string, Stored>();
  private dir = "";

  constructor(workspace: string) {
    if (!workspace) return;
    const dir = path.join(workspace, ".arc", "tasks");
    try {
      fs.mkdirSync(dir, { recursive: true, mode: 0o700 });
    } catch (e) {
      console.error(`arc: tasks kept in memory only: ${dir} is not writable (${(e as Error).message})`);
      return;
    }
    this.dir = dir;
    for (const name of fs.readdirSync(dir)) {
      if (!name.endsWith(".json")) continue;
      let st: Stored;
      try {
        st = JSON.parse(fs.readFileSync(path.join(dir, name), "utf8"));
      } catch {
        continue;
      }
      if (!st?.task?.id) continue;
      if (!terminal(st.task.status?.state)) {
        // The process that ran it is gone, and with it the work.
        const now = new Date().toISOString();
        st.task.status = { state: TaskState.TASK_STATE_FAILED, timestamp: now, message: {
          messageId: randomUUID(), contextId: st.task.contextId, taskId: st.task.id, role: Role.ROLE_AGENT,
          parts: [{ content: { $case: "text", value: "the harness restarted while this task was running" },
            metadata: undefined, filename: "", mediaType: "" }],
          metadata: undefined, extensions: [], referenceTaskIds: [] } };
        st.updated = Date.now();
        this.write(st);
      }
      this.byID.set(st.task.id, st);
    }
  }

  async save(task: Task, _context: ServerCallContext): Promise<void> {
    const st = { task: structuredClone(task), updated: Date.now() };
    this.byID.set(task.id, st);
    this.write(st);
    this.evict();
  }

  async load(taskId: string, _context: ServerCallContext): Promise<Task | undefined> {
    const st = this.byID.get(taskId);
    return st ? structuredClone(st.task) : undefined;
  }

  async list(params: ListTasksRequest, _context: ServerCallContext): Promise<ListTasksResponse> {
    const tasks = [...this.byID.values()]
      .filter((st) => !params.contextId || st.task.contextId === params.contextId)
      .sort((a, b) => b.updated - a.updated)
      .map((st) => structuredClone(st.task));
    const size = params.pageSize || tasks.length;
    return { tasks: tasks.slice(0, size), nextPageToken: "", pageSize: size, totalSize: tasks.length };
  }

  private write(st: Stored): void {
    if (!this.dir) return;
    const file = path.join(this.dir, `${st.task.id}.json`);
    try {
      fs.writeFileSync(`${file}.tmp`, JSON.stringify(st), { mode: 0o600 });
      fs.renameSync(`${file}.tmp`, file);
    } catch {
      // a full or read-only workspace costs durability, never the turn
    }
  }

  private evict(): void {
    if (this.byID.size <= KEEP_TASKS) return;
    const done = [...this.byID.values()].filter((st) => terminal(st.task.status?.state)).sort((a, b) => a.updated - b.updated);
    for (const st of done.slice(0, this.byID.size - KEEP_TASKS)) {
      this.byID.delete(st.task.id);
      if (this.dir) fs.rmSync(path.join(this.dir, `${st.task.id}.json`), { force: true });
    }
  }
}
