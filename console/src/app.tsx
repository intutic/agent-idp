import { useEffect, useState } from "preact/hooks";
import { api, ApiError, dollars, getToken, setToken, type Agent, type AgentDetail, type Approval, type EfficiencyReport, type Finding, type Me, type Tenant, type Counts } from "./api";
import { authConfig, completeSignIn, signIn, type AuthConfig } from "./auth";

type Route = { page: "agents" } | { page: "agent"; namespace: string; name: string } | { page: "approvals" } | { page: "tenants" } | { page: "efficiency" };

function parseRoute(hash: string): Route {
  const parts = hash.replace(/^#\/?/, "").split("/").filter(Boolean);
  if (parts[0] === "agents" && parts.length === 3) return { page: "agent", namespace: parts[1], name: parts[2] };
  if (parts[0] === "approvals") return { page: "approvals" };
  if (parts[0] === "tenants") return { page: "tenants" };
  if (parts[0] === "efficiency") return { page: "efficiency" };
  return { page: "agents" };
}

function useRoute(): Route {
  const [route, setRoute] = useState<Route>(parseRoute(location.hash));
  useEffect(() => {
    const onChange = () => setRoute(parseRoute(location.hash));
    addEventListener("hashchange", onChange);
    return () => removeEventListener("hashchange", onChange);
  }, []);
  return route;
}

function usd(v: number | undefined) { return v === undefined ? "–" : `$${v.toFixed(4)}`; }
function tokens(u: Counts | undefined) { return u ? (u.tokensIn + u.tokensOut).toLocaleString() : "–"; }
const byteFormat = new Intl.NumberFormat(undefined, { notation: "compact", style: "unit", unit: "byte", unitDisplay: "narrow" });
// A vendor-hosted model's tokens are the vendor's to count; the platform counts its traffic.
function vendor(u: Counts | undefined) {
  return u && u.vendorRequests ? ` · ${u.vendorRequests.toLocaleString()} vendor requests (${byteFormat.format(u.vendorBytes)})` : "";
}
function when(s: string | undefined) { return s ? new Date(s).toLocaleString() : "–"; }

export function App() {
  const [me, setMe] = useState<Me | null>(null);
  const [authError, setAuthError] = useState<string>("");
  const [token, setTokenState] = useState(getToken());
  const route = useRoute();

  useEffect(() => {
    completeSignIn().then((done) => { if (done) setTokenState(getToken()); }).catch((e: Error) => setAuthError(e.message));
  }, []);

  useEffect(() => {
    if (!token) { setMe(null); return; }
    setToken(token);
    api.me().then((m) => { setMe(m); setAuthError(""); }).catch((e: ApiError) => {
      setMe(null);
      setAuthError(e.status === 401 ? "Your session has expired or the token was refused. Sign in again." : e.message);
    });
  }, [token]);

  if (!me) return <SignIn token={token} onToken={setTokenState} error={authError} />;

  return (
    <div class="shell">
      <header>
        <a class="brand" href="#/agents">Agent-IDP</a>
        <nav>
          <a href="#/agents" class={route.page === "agents" || route.page === "agent" ? "on" : ""}>Agents</a>
          <a href="#/approvals" class={route.page === "approvals" ? "on" : ""}>Approvals</a>
          <a href="#/tenants" class={route.page === "tenants" ? "on" : ""}>Tenants</a>
          <a href="#/efficiency" class={route.page === "efficiency" ? "on" : ""}>Efficiency</a>
        </nav>
        <span class="who" title={(me.groups ?? []).join(", ")}>{me.username}</span>
        <button class="ghost" onClick={() => { setToken(""); setTokenState(""); }}>Sign out</button>
      </header>
      <main>
        {route.page === "agents" && <Agents />}
        {route.page === "agent" && <AgentPage namespace={route.namespace} name={route.name} />}
        {route.page === "efficiency" && <Efficiency />}
        {route.page === "approvals" && <Approvals me={me} />}
        {route.page === "tenants" && <Tenants />}
      </main>
    </div>
  );
}

function SignIn({ token, onToken, error }: { token: string; onToken: (t: string) => void; error: string }) {
  const [draft, setDraft] = useState(token);
  const [provider, setProvider] = useState<AuthConfig | null>(null);
  const [redirectError, setRedirectError] = useState("");
  useEffect(() => { authConfig().then(setProvider).catch(() => setProvider(null)); }, []);
  return (
    <div class="signin">
      <h1>Agent-IDP</h1>
      {provider && (
        <>
          <p>Sign in with your organisation's account. Everything you see is what your account may read; every decision you take is recorded under your name.</p>
          <button type="button" onClick={() => { signIn(provider).catch((e: Error) => setRedirectError(e.message)); }}>Sign in with {new URL(provider.issuerURL).host}</button>
          <p class="muted">Or use a Kubernetes token instead:</p>
        </>
      )}
      <p>Paste a Kubernetes bearer token. Everything you see is what this token may read; every decision you take is recorded under its name.</p>
      <pre>kubectl create token &lt;serviceaccount&gt; -n &lt;namespace&gt; --duration=1h</pre>
      <form onSubmit={(e) => { e.preventDefault(); onToken(draft.trim()); }}>
        <input type="password" value={draft} onInput={(e) => setDraft((e.target as HTMLInputElement).value)} placeholder="eyJhbGciOi…" autofocus />
        <button type="submit">Sign in</button>
      </form>
      {(redirectError || error) && <p class="error">{redirectError || error}</p>}
    </div>
  );
}

function useLoad<T>(load: () => Promise<T>, deps: unknown[]) {
  const [data, setData] = useState<T | null>(null);
  const [error, setError] = useState("");
  const [tick, setTick] = useState(0);
  useEffect(() => {
    let live = true;
    load().then((d) => { if (live) { setData(d); setError(""); } }).catch((e: Error) => { if (live) setError(e.message); });
    return () => { live = false; };
  }, [...deps, tick]);
  return { data, error, reload: () => setTick((t) => t + 1) };
}

function Agents() {
  const { data, error } = useLoad(() => api.agents(), []);
  if (error) return <p class="error">{error}</p>;
  if (!data) return <p class="muted">Loading…</p>;
  const agents: Agent[] = data.agents;
  return (
    <section>
      <h2>Agents <span class="count">{agents.length}</span></h2>
      {agents.length === 0 && <p class="muted">No agents are visible to this token.</p>}
      <table>
        <thead><tr><th>Agent</th><th>State</th><th>Harness</th><th>Model</th><th>Risk</th><th>Tokens 24h</th><th>Cost 24h</th><th>Cost 30d</th><th>Anomalies 24h</th></tr></thead>
        <tbody>
          {agents.map((a) => (
            <tr key={`${a.namespace}/${a.name}`}>
              <td><a href={`#/agents/${a.namespace}/${a.name}`}>{a.namespace}/{a.name}</a></td>
              <td><Phase phase={a.phase} ready={a.ready} /></td>
              <td>{a.harness}{a.sandboxed ? " · sandboxed" : ""}</td>
              <td>{a.model}</td>
              <td><Risk score={a.riskScore} factors={a.riskFactors} /></td>
              <td class="num">{tokens(a.usage24h)}</td>
              <td class="num">{usd(a.usage24h?.usdCost)}</td>
              <td class="num">{usd(a.usage30d?.usdCost)}</td>
              <td class="num">{a.anomalies24h ?? "–"}</td>
            </tr>
          ))}
        </tbody>
      </table>
    </section>
  );
}

function Phase({ phase, ready }: { phase: string; ready: boolean }) {
  const tone = ready ? "ok" : phase === "Failed" || phase === "Degraded" ? "bad" : "warn";
  return <span class={`pill ${tone}`}>{phase || "Unknown"}</span>;
}

function Risk({ score, factors }: { score: number; factors?: string[] }) {
  const tone = score >= 60 ? "bad" : score >= 30 ? "warn" : "ok";
  return <span class={`pill ${tone}`} title={(factors ?? []).join("\n")}>{score}</span>;
}

function AgentPage({ namespace, name }: { namespace: string; name: string }) {
  const { data, error } = useLoad(() => api.agent(namespace, name), [namespace, name]);
  if (error) return <p class="error">{error}</p>;
  if (!data) return <p class="muted">Loading…</p>;
  const a: AgentDetail = data;
  return (
    <section>
      <p><a href="#/agents">← Agents</a></p>
      <h2>{a.namespace}/{a.name} <Phase phase={a.phase} ready={a.ready} /></h2>
      <dl class="facts">
        <dt>Harness</dt><dd>{a.harness}{a.sandboxed ? " (sandboxed)" : ""}</dd>
        <dt>Model</dt><dd>{a.model}</dd>
        <dt>Tenant</dt><dd>{a.tenant ?? "–"}</dd>
        <dt>Endpoint</dt><dd>{a.endpoint ? <code>{a.endpoint}</code> : "–"}</dd>
        <dt>Risk</dt><dd><Risk score={a.riskScore} factors={a.riskFactors} /> {(a.riskFactors ?? []).join("; ")}</dd>
        <dt>Usage 24h</dt><dd>{tokens(a.usage24h)} tokens · {usd(a.usage24h?.usdCost)}{vendor(a.usage24h)}</dd>
        <dt>Usage 30d</dt><dd>{tokens(a.usage30d)} tokens · {usd(a.usage30d?.usdCost)}{vendor(a.usage30d)}</dd>
        {(a.usage30d?.memberReported ?? []).map((c) => (
          <>
            <dt>Reported by {c.cluster} ({c.operator}), 30d</dt>
            <dd>{tokens(c)} tokens · {usd(c.usdCost)} · {c.sandboxSeconds.toLocaleString()} sandbox s · {c.a2aCalls.toLocaleString()} calls{vendor(c)}</dd>
          </>
        ))}
      </dl>
      <h3>Conditions</h3>
      <table>
        <thead><tr><th>Type</th><th>Status</th><th>Reason</th><th>Message</th></tr></thead>
        <tbody>{a.conditions.map((c) => (
          <tr key={c.type}><td>{c.type}</td><td><span class={`pill ${c.status === "True" ? "ok" : c.status === "False" ? "bad" : "warn"}`}>{c.status}</span></td><td>{c.reason}</td><td class="wrap">{c.message}</td></tr>
        ))}</tbody>
      </table>
      <h3>Sessions <span class="count">{a.sessions.length}</span></h3>
      <table>
        <thead><tr><th>Session</th><th>Phase</th><th>Started</th><th>Ended</th><th>Tokens</th><th>Cost</th></tr></thead>
        <tbody>{a.sessions.map((s) => (
          <tr key={s.name}><td>{s.name}</td><td>{s.phase}</td><td>{when(s.startedAt)}</td><td>{when(s.endedAt)}</td><td class="num">{(s.tokensIn + s.tokensOut).toLocaleString()}</td><td class="num">{s.usdCost ?? "–"}</td></tr>
        ))}</tbody>
      </table>
      <h3>Anomalies, last 30 days <span class="count">{a.anomalies.length}</span></h3>
      {a.anomalies.length === 0 ? <p class="muted">None.</p> : (
        <table>
          <thead><tr><th>Minute</th><th>Metric</th><th>Value</th><th>Baseline</th><th>z / score</th><th>Model</th><th>Attribution</th></tr></thead>
          <tbody>{a.anomalies.map((x) => (
            <tr key={`${x.metric}${x.bucketStart}`}><td>{when(x.bucketStart)}</td><td>{x.metric}</td><td class="num">{x.value.toFixed(1)}</td><td class="num">{x.baseline.toFixed(1)}</td><td class="num">{x.attribution ? x.z.toFixed(3) : x.z.toFixed(1)}</td><td>{x.model}</td><td>{shares(x.attribution)}</td></tr>
          ))}</tbody>
        </table>
      )}
    </section>
  );
}

// shares renders a multivariate verdict's top three feature shares: "tokens_out_per_call 71%, …".
function shares(attribution?: Record<string, number>): string {
  if (!attribution) return "";
  return Object.entries(attribution).sort((a, b) => b[1] - a[1]).slice(0, 3)
    .map(([name, share]) => `${name} ${Math.round(100 * share)}%`).join(", ");
}

function Approvals({ me }: { me: Me }) {
  const [phase, setPhase] = useState("Pending");
  const { data, error, reload } = useLoad(() => api.approvals(phase), [phase]);
  const [busy, setBusy] = useState("");
  const [failure, setFailure] = useState("");
  const decide = async (a: Approval, verdict: "Approve" | "Deny") => {
    setBusy(`${a.namespace}/${a.name}`); setFailure("");
    try { await api.decide(a.namespace, a.name, verdict, ""); reload(); }
    catch (e) { setFailure((e as Error).message); }
    finally { setBusy(""); }
  };
  return (
    <section>
      <h2>Approvals</h2>
      <div class="bar">
        {["Pending", "Approved", "Denied", "Expired", "all"].map((p) => (
          <button key={p} class={phase === p ? "on" : "ghost"} onClick={() => setPhase(p)}>{p}</button>
        ))}
      </div>
      {error && <p class="error">{error}</p>}
      {failure && <p class="error">{failure}</p>}
      {!data && !error && <p class="muted">Loading…</p>}
      {data && data.approvals.length === 0 && <p class="muted">Nothing here.</p>}
      {data && data.approvals.length > 0 && (
        <table>
          <thead><tr><th>Request</th><th>Agent</th><th>Subject</th><th>Expires</th><th>Decisions</th><th></th></tr></thead>
          <tbody>{data.approvals.map((a) => (
            <tr key={`${a.namespace}/${a.name}`}>
              <td>{a.namespace}/{a.name}<br /><span class="muted">{a.policy}</span></td>
              <td><a href={`#/agents/${a.namespace}/${a.agent}`}>{a.agent}</a></td>
              <td class="wrap">{a.subject.kind}{a.subject.tool ? ` · ${a.subject.tool}` : ""}{a.subject.summary ? ` — ${a.subject.summary}` : ""}{a.subject.estimatedUSD ? ` · est. $${a.subject.estimatedUSD}` : ""}</td>
              <td>{when(a.expiresAt)}</td>
              <td class="wrap">{(a.decisions ?? []).map((d) => `${d.verdict} by ${d.by}`).join("; ") || "–"}</td>
              <td class="actions">
                {a.phase === "Pending" && !(a.decisions ?? []).some((d) => d.by === me.username) && (
                  <>
                    <button disabled={busy !== ""} onClick={() => decide(a, "Approve")}>Approve</button>
                    <button class="danger" disabled={busy !== ""} onClick={() => decide(a, "Deny")}>Deny</button>
                  </>
                )}
              </td>
            </tr>
          ))}</tbody>
        </table>
      )}
    </section>
  );
}

function Tenants() {
  const { data, error } = useLoad(() => api.tenants(), []);
  if (error) return <p class="error">{error}</p>;
  if (!data) return <p class="muted">Loading…</p>;
  const tenants: Tenant[] = data.tenants;
  return (
    <section>
      <h2>Tenants <span class="count">{tenants.length}</span></h2>
      <table>
        <thead><tr><th>Tenant</th><th>Residency</th><th>Isolation</th><th>Agents</th><th>Tokens 24h</th><th>Cost 24h</th><th>Cost 30d</th><th>Ready</th></tr></thead>
        <tbody>{tenants.map((t) => {
          const ready = t.conditions.find((c) => c.type === "Ready");
          return (
            <tr key={t.name}>
              <td>{t.name}</td><td>{t.residency ?? "–"}</td><td>{t.isolationMode ?? "–"}</td><td class="num">{t.agents}</td>
              <td class="num">{tokens(t.usage24h)}</td><td class="num">{usd(t.usage24h?.usdCost)}</td><td class="num">{usd(t.usage30d?.usdCost)}</td>
              <td><span class={`pill ${ready?.status === "True" ? "ok" : "warn"}`}>{ready?.status ?? "Unknown"}</span></td>
            </tr>
          );
        })}</tbody>
      </table>
    </section>
  );
}

// notEvaluated is why a report was not evaluated, in plain words.
const notEvaluated: Record<string, string> = {
  NoTrafficSignal: "No request metrics for this pool",
  NoUtilizationSource: "No usage data yet",
  WindowNotElapsed: "Not observed for long enough yet",
  SourceUnavailable: "A data source was unreachable; showing the last findings",
};

function Efficiency() {
  const { data, error, reload } = useLoad(() => api.efficiency(), []);
  if (error) return <><p class="error" role="alert">Could not load the efficiency reports: {error}</p><button class="ghost" onClick={reload}>Try again</button></>;
  if (!data) return <p class="muted">Loading…</p>;
  const clusters = data.reports.some((r) => r.cluster);
  return (
    <section>
      <h2>Efficiency <span class="count">{data.reports.length}</span></h2>
      {data.reports.length === 0 ? (
        <p class="muted">No efficiency reports are visible to this token. The platform writes them only when the chart value <code>operator.env.efficiency.enabled</code> is <code>true</code>.</p>
      ) : (
        <table class="efficiency">
          <thead><tr><th>Target</th><th class="wide">Namespace</th>{clusters && <th class="wide">Cluster</th>}<th>Finding</th><th class="wide">Confidence</th><th class="num">Saves per month</th></tr></thead>
          <tbody>{data.reports.map((r) => <ReportRows key={`${r.namespace}/${r.name}`} report={r} clusters={clusters} />)}</tbody>
        </table>
      )}
    </section>
  );
}

function ReportRows({ report: r, clusters }: { report: EfficiencyReport; clusters: boolean }) {
  const [open, setOpen] = useState(false);
  const id = `report-${r.namespace}-${r.name}`;
  const findings = r.findings ?? [];
  const why = r.evaluated ? "" : notEvaluated[r.reason ?? ""] ?? r.reason ?? "Not evaluated yet";
  return (
    <>
      <tr>
        <td>
          <button class="disclose" aria-expanded={open} aria-controls={id} onClick={() => setOpen(!open)}>
            <svg width="12" height="12" viewBox="0 0 12 12" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M4.5 2.5 8 6l-3.5 3.5" /></svg>
            <span>{r.target.name}<br /><span class="muted">{r.target.kind}<span class="narrow">{r.target.namespace && ` in ${r.target.namespace}`}{r.cluster && ` on ${r.cluster} (${r.operator || "operator not known"})`}</span></span></span>
          </button>
        </td>
        <td class="wide">{r.target.namespace ?? "–"}</td>
        {clusters && <td class="wide">{r.cluster ?? "–"}{r.operator && <><br /><span class="muted">{r.operator}</span></>}</td>}
        <td class="wrap">{findings[0]?.summary} {(why || !findings.length) && <span class="muted">{why || "Nothing to change"}</span>}</td>
        <td class="wide">{findings[0]?.confidence ?? "–"}</td>
        <td class="num">{dollars(r.monthlySavings)}</td>
      </tr>
      <tr id={id} hidden={!open}>
        <td colSpan={clusters ? 6 : 5} class="detail">
          {why && <p>{why}.</p>}
          <p class="muted">{r.monthlyCost ? `Costs ${dollars(r.monthlyCost)} per month, from ${r.costSource}.` : "What it costs is not known."}{r.costPerMillionTokens && ` A million tokens cost ${dollars(r.costPerMillionTokens)}.`}</p>
          {findings.map((f, i) => <FindingDetail key={i} finding={f} />)}
        </td>
      </tr>
    </>
  );
}

function FindingDetail({ finding: f }: { finding: Finding }) {
  const [copied, setCopied] = useState("");
  const copy = async (patch: string) => {
    try { await navigator.clipboard.writeText(patch); setCopied("Copied"); }
    catch { setCopied("The browser refused to copy. Select the text instead."); }
  };
  const { evidence = [], patch } = f;
  return (
    <div class="finding">
      <h3>{f.summary}</h3>
      <p class="muted">{f.confidence} confidence · {f.monthlySavings ? `saves ${dollars(f.monthlySavings)} per month` : "saving not known"} · first seen {when(f.firstObserved)}</p>
      {evidence.length > 0 && <dl class="facts">{evidence.map((e) => <><dt>{e.name}</dt><dd>{e.value}</dd></>)}</dl>}
      {patch && (
        <>
          <p>Merge patch, for you to review and apply:</p>
          <pre>{patch}</pre>
          <p class="bar"><button class="ghost" onClick={() => copy(patch)}>Copy patch</button><span role="status" class="muted">{copied}</span></p>
        </>
      )}
    </div>
  );
}
