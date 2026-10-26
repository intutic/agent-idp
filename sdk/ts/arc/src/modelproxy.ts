// The session model proxy: one model URL per conversation, for a framework or CLI that keeps its
// model URL in a config file (or builds its model once) and so cannot add a per-turn header. A
// call to http://127.0.0.1:<port>/s/<key>/v1/... goes on to the platform's model with the session
// header registered for key. The TypeScript twin of arc_shim's session_model_url.

import * as http from "node:http";
import * as https from "node:https";
import type { AddressInfo } from "node:net";
import type { Runtime } from "./runtime.ts";
import { SESSION_HEADER } from "./runtime.ts";

/** key -> the platform session its calls are attributed to. */
const sessions = new Map<string, string>();
let started: Promise<number> | undefined;

/**
 * The model URL for key (a conversation, or a framework's own session id), its calls carrying
 * sessionID's header; registering again moves the key to another session. One proxy for the
 * process, on 127.0.0.1 and ARC_MODEL_PROXY_PORT (4010), so a saved URL outlives a restart.
 * A key never registered goes on without the header.
 */
export async function sessionModelURL(rt: Runtime, key: string, sessionID: string): Promise<string> {
  sessions.set(key, sessionID);
  started ??= listen(rt, Number(process.env.ARC_MODEL_PROXY_PORT || 4010));
  const upstreamPath = new URL(rt.modelBaseURL).pathname.replace(/\/$/, "");
  return `http://127.0.0.1:${await started}/s/${encodeURIComponent(key)}${upstreamPath}`;
}

function listen(rt: Runtime, port: number): Promise<number> {
  const upstream = new URL(rt.modelBaseURL);
  const client = upstream.protocol === "https:" ? https : http;
  const server = http.createServer((req, res) => {
    const m = /^\/s\/([^/?]+)(\/.*)?$/.exec(req.url ?? "");
    if (!m) return void res.writeHead(404).end();
    const headers: http.OutgoingHttpHeaders = { ...req.headers, host: upstream.host };
    const session = sessions.get(decodeURIComponent(m[1]));
    if (session) headers[SESSION_HEADER.toLowerCase()] = session;
    // No deadline of the proxy's own: a model call ends with the turn (ARC-16).
    const out = client.request(new URL(m[2] ?? "/", upstream), { method: req.method, headers }, (up) => {
      res.writeHead(up.statusCode ?? 502, up.headers);
      up.pipe(res);
    });
    out.on("error", (e) => (res.headersSent ? res.destroy(e) : res.writeHead(502).end(String(e))));
    res.on("close", () => out.destroy()); // the caller gave up: so does the call
    req.pipe(out);
  });
  return new Promise((resolve, reject) => {
    server.once("error", (e: NodeJS.ErrnoException) => {
      if (e.code !== "EADDRINUSE" || port === 0) return reject(e);
      console.error(`arc: the model proxy cannot listen on ${port} (in use); a saved model URL will not outlive a restart`);
      resolve(listen(rt, 0));
    });
    server.listen(port, "127.0.0.1", () => {
      server.unref();
      resolve((server.address() as AddressInfo).port);
    });
  });
}
