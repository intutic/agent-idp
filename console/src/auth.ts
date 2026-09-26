// OIDC sign-in: Authorization Code with PKCE (RFC 7636) against the provider the API names at
// /api/v1/auth/config — the chart's bundled Dex under /dex on this same origin, or any issuer a
// deployment configures. The console is a public client: no secret, the code bound to a
// verifier that never leaves this tab. The ID token it receives is the bearer the API verifies
// and impersonates, stored where a pasted token goes, so every API call is unchanged.

import { setToken } from "./api";

export type AuthConfig = { issuerURL: string; clientID: string };

const PENDING_KEY = "agentidp.pkce";

export async function authConfig(): Promise<AuthConfig | null> {
  const res = await fetch("/api/v1/auth/config");
  return res.ok ? ((await res.json()) as AuthConfig) : null;
}

type Discovery = { authorization_endpoint: string; token_endpoint: string };

async function discover(issuer: string): Promise<Discovery> {
  const res = await fetch(`${issuer.replace(/\/$/, "")}/.well-known/openid-configuration`);
  if (!res.ok) throw new Error(`the sign-in provider did not answer (${res.status})`);
  return (await res.json()) as Discovery;
}

function base64url(bytes: Uint8Array): string {
  return btoa(String.fromCharCode(...bytes)).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
}

function randomString(): string {
  return base64url(crypto.getRandomValues(new Uint8Array(32)));
}

// challengeFor is the S256 code challenge for a verifier (RFC 7636 §4.2).
export async function challengeFor(verifier: string): Promise<string> {
  return base64url(new Uint8Array(await crypto.subtle.digest("SHA-256", new TextEncoder().encode(verifier))));
}

function redirectURI(): string {
  return `${location.origin}/console/callback`;
}

// signIn sends the browser to the provider; it comes back to /console/callback.
export async function signIn(cfg: AuthConfig): Promise<void> {
  const endpoints = await discover(cfg.issuerURL);
  const verifier = randomString();
  const state = randomString();
  sessionStorage.setItem(PENDING_KEY, JSON.stringify({ verifier, state, tokenEndpoint: endpoints.token_endpoint, clientID: cfg.clientID }));
  const params = new URLSearchParams({
    response_type: "code", client_id: cfg.clientID, redirect_uri: redirectURI(), scope: "openid email profile groups",
    state, code_challenge: await challengeFor(verifier), code_challenge_method: "S256",
  });
  location.assign(`${endpoints.authorization_endpoint}?${params}`);
}

// completeSignIn finishes a redirect back from the provider, if this page load is one: it
// checks the state, exchanges the code with the verifier, keeps the ID token and returns the
// console to its own URL. Resolves false when there was nothing to finish.
export async function completeSignIn(): Promise<boolean> {
  if (!location.pathname.endsWith("/console/callback")) return false;
  const query = new URLSearchParams(location.search);
  const pending = JSON.parse(sessionStorage.getItem(PENDING_KEY) ?? "null") as
    { verifier: string; state: string; tokenEndpoint: string; clientID: string } | null;
  sessionStorage.removeItem(PENDING_KEY);
  history.replaceState(null, "", "/console/#/agents");
  if (query.get("error")) throw new Error(`sign-in failed: ${query.get("error_description") ?? query.get("error")}`);
  if (!pending || query.get("state") !== pending.state || !query.get("code")) throw new Error("sign-in failed: this reply does not belong to a sign-in started here");
  const res = await fetch(pending.tokenEndpoint, {
    method: "POST",
    headers: { "Content-Type": "application/x-www-form-urlencoded" },
    body: new URLSearchParams({
      grant_type: "authorization_code", code: query.get("code")!, redirect_uri: redirectURI(),
      client_id: pending.clientID, code_verifier: pending.verifier,
    }),
  });
  if (!res.ok) throw new Error(`sign-in failed: the provider refused the code (${res.status})`);
  const { id_token: idToken } = (await res.json()) as { id_token?: string };
  if (!idToken) throw new Error("sign-in failed: the provider returned no ID token");
  setToken(idToken);
  return true;
}
