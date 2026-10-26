// A network sandbox session for the AI SDK Harness that is this container: the harness's files,
// processes and localhost ports are the container's own. The platform's sandbox (gVisor or Kata,
// its egress policy and no credentials) is what contains the agent, so the harness needs no
// sandbox of its own inside it; the AI SDK's sandbox providers (Vercel's, just-bash) are for an
// app that has none.
import { spawn, type ChildProcess } from "node:child_process";
import * as fs from "node:fs";
import * as fsp from "node:fs/promises";
import * as path from "node:path";
import { Readable } from "node:stream";
import { pipeline } from "node:stream/promises";
import type { HarnessV1NetworkSandboxSession } from "@ai-sdk/harness";

/** Every process a session started that has not exited: stopped with the harness (the bridge outlives its parent otherwise). */
const children = new Set<ChildProcess>();
process.on("exit", () => {
  for (const c of children) c.kill();
});
for (const sig of ["SIGTERM", "SIGINT"] as const) process.once(sig, () => process.exit(0));

function track(child: ChildProcess): ChildProcess {
  children.add(child);
  child.once("exit", () => children.delete(child));
  return child;
}

async function readOrNull<T>(read: () => Promise<T>): Promise<T | null> {
  try {
    return await read();
  } catch (e) {
    if ((e as NodeJS.ErrnoException).code === "ENOENT") return null;
    throw e;
  }
}

/**
 * The session: id names it, workDir is where the harness works, home is the HOME of every process
 * it starts (the bridge keeps its bootstrap there), port the one its bridge listens on, env what
 * else those processes get (the bridge passes it on to the CLI).
 */
export function localSandboxSession(id: string, workDir: string, home: string, port: number,
  env: Record<string, string>): HarnessV1NetworkSandboxSession {
  const base = { ...process.env, ...env, HOME: home };
  const write = async (file: string) => {
    await fsp.mkdir(path.dirname(file), { recursive: true });
    return file;
  };
  const session: HarnessV1NetworkSandboxSession = {
    id,
    description: "the harness's own container, inside the platform's sandbox",
    defaultWorkingDirectory: workDir,
    ports: port ? [port] : [],
    readFile: ({ path: p }) => readOrNull(async () => {
      await fsp.access(p);
      return Readable.toWeb(fs.createReadStream(p)) as ReadableStream<Uint8Array>;
    }),
    readBinaryFile: ({ path: p }) => readOrNull(async () => new Uint8Array(await fsp.readFile(p))),
    readTextFile: ({ path: p, encoding, startLine, endLine }) => readOrNull(async () => {
      const text = await fsp.readFile(p, { encoding: (encoding ?? "utf8") as BufferEncoding });
      if (startLine === undefined && endLine === undefined) return text;
      return text.split("\n").slice((startLine ?? 1) - 1, endLine).join("\n");
    }),
    writeFile: async ({ path: p, content }) => {
      await pipeline(Readable.fromWeb(content as import("node:stream/web").ReadableStream), fs.createWriteStream(await write(p)));
    },
    writeBinaryFile: async ({ path: p, content }) => fsp.writeFile(await write(p), content),
    writeTextFile: async ({ path: p, content, encoding }) => fsp.writeFile(await write(p), content, { encoding: (encoding ?? "utf8") as BufferEncoding }),
    spawn: async ({ command, workingDirectory, env: extra, abortSignal }) => {
      const child = track(spawn("sh", ["-c", command], { cwd: workingDirectory ?? workDir, env: { ...base, ...extra },
        signal: abortSignal, stdio: ["ignore", "pipe", "pipe"] }));
      const exited = new Promise<{ exitCode: number }>((resolve) => child.once("close", (code) => resolve({ exitCode: code ?? 1 })));
      child.once("error", () => {}); // an abort: the exit is reported by close
      return {
        pid: child.pid,
        stdout: Readable.toWeb(child.stdout!) as ReadableStream<Uint8Array>,
        stderr: Readable.toWeb(child.stderr!) as ReadableStream<Uint8Array>,
        wait: () => exited,
        kill: async () => void child.kill(),
      };
    },
    run: async ({ command, workingDirectory, env: extra, abortSignal }) => {
      const child = spawn("sh", ["-c", command], { cwd: workingDirectory ?? workDir, env: { ...base, ...extra },
        signal: abortSignal, stdio: ["ignore", "pipe", "pipe"] });
      let stdout = "";
      let stderr = "";
      child.stdout.on("data", (b) => (stdout += b));
      child.stderr.on("data", (b) => (stderr += b));
      const exitCode = await new Promise<number>((resolve) => {
        child.once("close", (code) => resolve(code ?? 1));
        child.once("error", () => resolve(1));
      });
      return { exitCode, stdout, stderr };
    },
    getPortEndpoint: async ({ port: p, protocol }) => ({ url: `${protocol === "ws" ? "ws" : "http"}://127.0.0.1:${p}` }),
    getPortUrl: async ({ port: p, protocol }) => `${protocol === "ws" ? "ws" : "http"}://127.0.0.1:${p}`,
    stop: async () => {},
    destroy: async () => {},
    restricted: () => session,
  };
  return session;
}
