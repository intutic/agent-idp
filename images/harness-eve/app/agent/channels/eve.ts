// eve's session routes answer only the harness: a caller presenting the bearer it minted when
// it started eve (ARC_EVE_TOKEN). eve listens on localhost only, but other processes share the pod.
import { timingSafeEqual } from "node:crypto";
import type { AuthFn } from "eve/channels/auth";
import { eveChannel } from "eve/channels/eve";

function harnessToken(): AuthFn<Request> {
  return async (request) => {
    const want = Buffer.from(`Bearer ${process.env.ARC_EVE_TOKEN ?? ""}`);
    const got = Buffer.from(request.headers.get("authorization") ?? "");
    if (!process.env.ARC_EVE_TOKEN || got.length !== want.length || !timingSafeEqual(got, want)) return null;
    return { attributes: {}, authenticator: "agentidp", principalId: "harness", principalType: "service" };
  };
}

export default eveChannel({ auth: [harnessToken()] });
