// The console talks only to internal/apiserver, with the bearer token the user pasted; the
// API impersonates that identity for every Kubernetes read and write, so what the console
// shows is exactly what the token's RBAC allows.

// vendorRequests and vendorBytes: a vendor-hosted model's traffic to its vendor, through its egress gateway.
export type Counts = {
  tokensIn: number; tokensOut: number; usdCost: number; sandboxSeconds: number; a2aCalls: number; vendorRequests: number; vendorBytes: number;
};
// memberReported is what member clusters reported of a placed agent: their word, kept apart.
export type ClusterUsage = Counts & { cluster: string; operator: string };
export type Usage = Counts & { memberReported?: ClusterUsage[] };
export type Condition = { type: string; status: string; reason?: string; message?: string; lastTransitionTime?: string };
export type Agent = {
  namespace: string; name: string; phase: string; ready: boolean; harness: string; model: string; sandboxed: boolean;
  tenant?: string; endpoint?: string; riskScore: number; riskFactors?: string[];
  usage24h?: Usage; usage30d?: Usage; anomalies24h?: number; created: string;
};
export type Session = {
  namespace: string; name: string; agent: string; contextId?: string; phase: string; startedAt?: string; endedAt?: string;
  tokensIn: number; tokensOut: number; usdCost?: string;
};
export type Anomaly = { metric: string; bucketStart: string; value: number; baseline: number; std: number; z: number; model: string; attribution?: Record<string, number> };
export type AgentDetail = Agent & { conditions: Condition[]; card?: Record<string, unknown>; sessions: Session[]; anomalies: Anomaly[] };
export type Tenant = {
  name: string; residency?: string; isolationMode?: string; quotas: Record<string, unknown>; conditions: Condition[];
  agents: number; usage24h?: Usage; usage30d?: Usage;
};
export type Decision = { by: string; verdict: string; decidedAt: string; comment?: string };
export type Approval = {
  namespace: string; name: string; agent: string; policy: string; phase: string;
  subject: { kind: string; tool?: string; estimatedUSD?: string; workflowRef?: string; step?: string; riskClasses?: string[]; summary?: string };
  expiresAt: string; decisions?: Decision[]; created: string;
};
// monthlyCost and monthlySavings are Kubernetes quantities in USD per 730-hour month; dollars() formats them.
export type Finding = {
  type: string; summary: string; confidence: string; evidence?: { name: string; value: string }[];
  monthlySavings?: string; patch?: string; firstObserved: string;
};
export type EfficiencyReport = {
  namespace: string; name: string; target: { kind: string; namespace?: string; name: string }; cluster?: string; operator?: string;
  evaluated: boolean; reason?: string; costSource?: string; monthlyCost?: string; monthlySavings?: string; costPerMillionTokens?: string; findings?: Finding[];
};
export type Me = { username: string; groups?: string[] };

const SUFFIX: Record<string, number> = { n: 1e-9, u: 1e-6, m: 1e-3, "": 1, k: 1e3, M: 1e6, G: 1e9 };
// dollars formats a quantity, in whole dollars from $10 up. One it does not understand is shown as it came.
export function dollars(quantity: string | undefined): string {
  if (quantity === undefined) return "–";
  const parts = /^(\d+(?:\.\d+)?)([numkMG]?)$/.exec(quantity);
  if (!parts) return quantity;
  const value = Number(parts[1]) * SUFFIX[parts[2]];
  const digits = value >= 10 ? 0 : 2;
  return `$${value.toLocaleString(undefined, { minimumFractionDigits: digits, maximumFractionDigits: digits })}`;
}

const TOKEN_KEY = "agentidp.token";

export function getToken(): string {
  try { return sessionStorage.getItem(TOKEN_KEY) ?? ""; } catch { return ""; }
}
export function setToken(token: string) {
  try { if (token) sessionStorage.setItem(TOKEN_KEY, token); else sessionStorage.removeItem(TOKEN_KEY); } catch { /* private mode */ }
}

export class ApiError extends Error {
  constructor(public status: number, message: string) { super(message); }
}

async function call<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await fetch(path, {
    ...init,
    headers: { ...(init?.headers ?? {}), Authorization: `Bearer ${getToken()}`, "Content-Type": "application/json" },
  });
  if (!res.ok) {
    let message = res.statusText;
    try { message = (await res.json()).error ?? message; } catch { /* not JSON */ }
    throw new ApiError(res.status, message);
  }
  return (await res.json()) as T;
}

export const api = {
  me: () => call<Me>("/api/v1/me"),
  namespaces: () => call<{ namespaces: string[] }>("/api/v1/namespaces"),
  agents: (namespace?: string) => call<{ agents: Agent[] }>(`/api/v1/agents${namespace ? `?namespace=${encodeURIComponent(namespace)}` : ""}`),
  agent: (namespace: string, name: string) => call<AgentDetail>(`/api/v1/agents/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}`),
  tenants: () => call<{ tenants: Tenant[] }>("/api/v1/tenants"),
  efficiency: () => call<{ reports: EfficiencyReport[] }>("/api/v1/efficiency"),
  approvals: (phase: string) => call<{ approvals: Approval[] }>(`/api/v1/approvals?phase=${encodeURIComponent(phase)}`),
  decide: (namespace: string, name: string, verdict: "Approve" | "Deny", comment: string) =>
    call<Approval>(`/api/v1/approvals/${encodeURIComponent(namespace)}/${encodeURIComponent(name)}/decision`, {
      method: "POST", body: JSON.stringify({ verdict, comment }),
    }),
};
