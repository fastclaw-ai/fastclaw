export interface StatusResponse {
  configured: boolean;
  registrationOpen?: boolean;
  running: boolean;
  port: number;
  mode?: string;
  version?: string;
  uptime: string;
  agents: AgentInfo[];
  channels: ChannelInfo[];
  provider: ProviderInfo;
  cronJobs?: number;
  plugins?: number;
  userId?: string;
  isAdmin?: boolean;
  users?: number;
  // Every agent in the deployment; super_admin only.
  totalAgents?: number;
}

export interface RegisterRequest {
  username: string;
  email: string;
  password: string;
  displayName?: string;
}

export async function register(req: RegisterRequest): Promise<MeResponse> {
  const res = await fetch("/api/register", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
  return res.json();
}

export async function getRegistration(): Promise<{ open: boolean }> {
  const res = await apiFetch("/api/admin/registration");
  return res.json();
}

export async function setRegistration(open: boolean): Promise<{ open: boolean }> {
  const res = await apiFetch("/api/admin/registration", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ open }),
  });
  return res.json();
}

export interface AgentInfo {
  id: string;
  name?: string;
  model: string;
  workspace: string;
}

export interface ChannelInfo {
  type: string;
  botUsername: string;
  enabled?: boolean;
  status?: string;
}

export interface ProviderInfo {
  name: string;
  model: string;
  apiBase: string;
  apiKey: string;
}

export interface AgentDetail {
  id: string;
  name?: string;
  description?: string;
  avatarUrl?: string;       // /api/agents/{id}/files/avatar.png — may 404
  userId?: string;          // owner's user id (agents.user_id)
  // role distinguishes agents the caller owns from agents accessed via
  // a public link. "viewer" gates UI out of configuration tabs
  // (Customize / Skills / Channels / Scheduler / Models). Backend
  // always sends one of these on /api/agents and /api/agents/{id}.
  role?: "owner" | "viewer";
  // isPublic: when true, anyone with the chat URL can chat with this
  // agent under their own user_id (sessions/memory partition per
  // chatter). Owner-editable from the Edit dialog. Default false.
  isPublic?: boolean;
  // shareModelConfig: when true, chatters using this agent inherit the
  // owner's user-scope + agent-scope model and provider configuration
  // (current "fall back to owner's keys" behavior). When false (default),
  // chatters see only their own user-scope + system — they bring their
  // own model/providers or the agent doesn't work for them.
  shareModelConfig?: boolean;
  model: string;
  workspace?: string;
  maxTokens?: number;
  temperature?: number;
  maxToolIterations?: number;
  thinking?: string;
  // promptMode is what the backend currently has saved on the
  // agents.defaults row. Empty / undefined = no override (runtime
  // falls back to "agent"). See AgentUpdatePayload.promptMode for
  // the allowed values. The built-in tool set the LLM sees is a
  // function of this mode — there's no separate allowlist field by
  // design. Extend tools via Plugin or MCP, not per-agent toggles.
  promptMode?: string;
  // splitReplies is the per-agent multi-bubble override. Applies to
  // web chat and every IM channel uniformly — when on, the agent emits
  // the SplitMessageMarker between bubbles and the renderer/dispatcher
  // honors it.
  // null / undefined / false-ish = single bubble per reply (default).
  splitReplies?: boolean | null;
  // autoPersist is the per-agent "remember the chatter automatically"
  // toggle. When on, every N turns the runtime fires an LLM-driven
  // distill pass that appends extracted facts to USER.md (chatter
  // profile) and MEMORY.md (long-term notes). Mainly needed in chatbot
  // mode — that mode's curated tool allowlist excludes write_file, so
  // this is the only path the agent has to remember a chatter across
  // sessions.
  autoPersist?: boolean | null;
  // sharedIdentity — when true, all channels share sessions and memory
  // with the web channel (owner's identity). Default false.
  sharedIdentity?: boolean;
  // plugins is the per-agent hook-plugin enable overlay: pluginID →
  // enabled. Missing keys fall back to the system-wide enable state
  // (visible via /api/plugins). null/undefined means "no per-agent
  // override at all".
  plugins?: Record<string, boolean> | null;
  soul?: string;
  skills?: string[];
  tools?: string[];
  createdAt?: string;
}

export interface SkillEnvSpec {
  name: string;
  description?: string;
  required?: boolean;
  secret?: boolean;
}

export interface SkillInfo {
  name: string;
  description: string;
  location: string;
  type: string;
  envSpec?: SkillEnvSpec[];
  /** scope "user" lists: the layer it comes from (mine, product, system). */
  source?: "mine" | "product" | "system";
}

export interface SkillEntryCfg {
  enabled?: boolean;
  apiKey?: string;
  env?: Record<string, string>;
}

// updateSkillEntries persists skill env / apiKey patches. When agentId
// is set the patch lands in cfg.Skills.AgentEntries[agentId] (per-agent
// override); otherwise configScope selects the caller's personal layer or
// the system default. Runtime resolution is agent → user → system.
export async function updateSkillEntries(
  entries: Record<string, SkillEntryCfg>,
  agentId?: string,
  configScope?: "user" | "system",
) {
  const body = agentId
    ? { skills: { agentEntries: { [agentId]: entries } } }
    : { skills: { entries } };
  const scopeQuery = !agentId && configScope ? `?scope=${configScope}` : "";
  const res = await apiFetch(`/api/config${scopeQuery}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  });
  return res.json();
}

export interface PluginInfo {
  id: string;
  type: string;
  version: string;
  status: string;
  enabled: boolean;
  config?: Record<string, unknown>;
}

export interface CronJobInfo {
  id: string;
  name: string;
  type: string;
  schedule: string;
  agentId: string;
  channel: string;
  chatId: string;
  message: string;
  enabled: boolean;
  lastRun?: string;
  nextRun?: string;
}

export interface ModelCost {
  input: number;
  output: number;
  cacheRead: number;
  cacheWrite: number;
}

export interface ModelEntry {
  id: string;
  name: string;
  reasoning: boolean;
  input: string[];
  cost: ModelCost;
  contextWindow: number;
  maxTokens: number;
}

export interface ProviderData {
  apiKey: string;
  apiBase: string;
  apiType?: string;
  authType?: string;
  models?: ModelEntry[];
}

export interface ConfigResponse {
  providers: Record<string, ProviderData>;
  agents: {
    defaults: {
      model: string;
      maxTokens: number;
      temperature: number;
      maxToolIterations: number;
    };
  };
  channels: Record<string, { enabled: boolean; botToken?: string }>;
  storage: { type: string; dsn?: string };
  sandbox?: {
    enabled: boolean;
    // Self-hosted: make the sandbox a hard boundary (every exec inside it).
    enforce?: boolean;
    backend?: string;
    // Legacy single-slot image field; read-only fallback. The per-
    // backend fields below are authoritative when set so switching
    // backends in the UI preserves each backend's last-entered value.
    image?: string;
    dockerImage?: string;
    e2bTemplate?: string;
    boxliteSnapshot?: string;
    e2bKey?: string;
    e2bApiUrl?: string;
    e2bDomain?: string;
    boxliteUrl?: string;
    boxliteKey?: string;
    boxlitePrefix?: string;
  };
  prefs?: {
    timezone?: string;
  };
  wechat?: {
    splitReplies?: boolean;
  };
  hooks: { enabled: boolean; token?: string; path?: string; port?: number };
  cronJobs?: Array<Record<string, unknown>>;
  skills?: {
    entries?: Record<string, SkillEntryCfg>;
    // Per-agent overrides, keyed agentID → skillName → entry. The UI
    // surfaces these only on the agent-scoped /agents/<id>/skills page;
    // SkillsLoader.SkillEnvVars resolves agentEntries[<agent>][<skill>]
    // first, falling back to the global entries map.
    agentEntries?: Record<string, Record<string, SkillEntryCfg>>;
  };
  teams?: Record<string, TeamEntry>;
  // Presentation hints the dashboard needs to render inheritance state
  // without re-resolving the scope chain client-side. systemDefaultModel
  // is the value `agents.defaults.model` would resolve to from system
  // scope alone — compare against `agents.defaults.model` (the merged
  // value) to know whether the caller has overridden at user scope.
  meta?: {
    systemDefaultModel?: string;
    serverTimezone?: string;
  };
}

export interface TeamEntry {
  description?: string;
  humanName?: string;
  name?: string;
  agents: string[];
  defaultAgent?: string;
  sessionId?: string;
  groupBehavior?: string;
  createdAt?: number;
  // The group's own picture (a small image data URL); empty shows the
  // members' avatars.
  avatarUrl?: string;
}

// Auth token for cloud mode. Set via setAuthToken() on login; empty in local mode.
let authToken = "";

export function setAuthToken(token: string) {
  authToken = token;
  if (token) {
    localStorage.setItem("fastclaw_token", token);
  } else {
    localStorage.removeItem("fastclaw_token");
  }
}

export function getAuthToken(): string {
  if (!authToken) {
    authToken = localStorage.getItem("fastclaw_token") || "";
  }
  return authToken;
}

// Wrapper around fetch that injects Authorization header when a token is set
// and always includes the cookie session for username/password logins. Cookie
// is the primary credential for the web UI; the bearer is only used by
// programmatic clients that put the token into localStorage manually.
//
// When the page URL carries `?actAs=<userId>`, the same param is mirrored
// into every API request so super_admin opening another user's resources
// (e.g. /agents/<id>/chat/<sid>/?actAs=<uid> reached from the admin Chats
// page) actually reads/writes against that user's scope. The middleware-
// level actAs lock makes these requests read-only.
export async function apiFetch(url: string, init?: RequestInit): Promise<Response> {
  const token = getAuthToken();
  const headers: Record<string, string> = {
    ...(init?.headers as Record<string, string> || {}),
  };
  if (token) {
    headers["Authorization"] = `Bearer ${token}`;
  }
  if (typeof window !== "undefined") {
    const pageActAs = new URLSearchParams(window.location.search).get("actAs");
    if (pageActAs && !/[?&]actAs=/.test(url)) {
      url += (url.includes("?") ? "&" : "?") + "actAs=" + encodeURIComponent(pageActAs);
    }
  }
  return fetch(url, { credentials: "same-origin", ...init, headers });
}

// Login + logout + me

export interface MeResponse {
  ok: boolean;
  user?: {
    id: string;
    username: string;
    email: string;
    role: string;
    displayName?: string;
    avatarUrl?: string;
    status: string;
    // -1 = unlimited, 0 = no self-creation, N>0 = up to N owned agents
    agentQuota?: number;
  };
  authMethod?: string;
  actAsUserId?: string;
  readOnly?: boolean;
  // 'self-hosted' (default) or 'hosted' — driven by FASTCLAW_DEPLOY
  // env var on the daemon. Frontend uses this to gate local-only
  // conveniences (open-in-Finder, future $EDITOR hooks).
  deployMode?: "self-hosted" | "hosted";
  error?: string;
}

export async function login(loginField: string, password: string): Promise<MeResponse> {
  const res = await fetch("/api/login", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ login: loginField, password }),
  });
  return res.json();
}

export async function logout(): Promise<void> {
  await apiFetch("/api/logout", { method: "POST" });
  setAuthToken("");
}

export async function getMe(): Promise<MeResponse> {
  const res = await apiFetch("/api/me");
  return res.json();
}

export async function updateMe(req: { displayName: string; avatarUrl: string }) {
  const res = await apiFetch("/api/me", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
  return res.json();
}

export async function changeMyPassword(req: { oldPassword: string; newPassword: string }) {
  const res = await apiFetch("/api/me/password", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
  return res.json();
}

// Onboard

export interface OnboardRequest {
  username: string;
  email: string;
  password: string;
  displayName?: string;
  provider?: string;
  apiBase?: string;
  apiKey?: string;
  apiType?: string;
  authType?: string;
  model?: string;
  agentName?: string;
  sandboxEnabled?: boolean;
  sandboxBackend?: string;
  sandboxImage?: string;
  sandboxE2BKey?: string;
  sandboxE2BApiUrl?: string;
  sandboxE2BDomain?: string;
  sandboxBoxliteUrl?: string;
  sandboxBoxliteKey?: string;
  sandboxBoxlitePrefix?: string;
}

export async function onboard(req: OnboardRequest): Promise<{ ok: boolean; error?: string }> {
  const res = await fetch("/api/onboard", {
    method: "POST",
    credentials: "same-origin",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
  return res.json();
}

// User management — admin-only at the top level (CRUD), admin-or-self
// for the nested resources (apikeys/agents under /api/users/{id}/...).
// The /api/admin/* prefix was removed in favor of flat resource paths;
// permission is enforced inside each handler.

export async function adminListUsers() {
  const res = await apiFetch("/api/users");
  return res.json();
}

export async function adminListAgents() {
  const res = await apiFetch("/api/agents?all=true");
  return res.json();
}

export async function adminCreateUser(req: {
  username: string;
  email: string;
  password: string;
  displayName?: string;
  role?: string;
  agentQuota?: number | null;
}) {
  const res = await apiFetch("/api/users", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
  return res.json();
}

export async function adminUpdateUser(
  id: string,
  req: { displayName?: string; role?: string; status?: string; agentQuota?: number | null },
) {
  const res = await apiFetch(`/api/users/${id}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
  return res.json();
}

export async function adminDeleteUser(id: string) {
  const res = await apiFetch(`/api/users/${id}`, { method: "DELETE" });
  return res.json();
}

export async function adminResetPassword(id: string, password: string) {
  const res = await apiFetch(`/api/users/${id}/password`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ password }),
  });
  return res.json();
}

// Apikeys (per-user)

export async function listApikeys() {
  const res = await apiFetch("/api/apikeys");
  return res.json();
}

export type ApikeyType = "admin" | "user" | "agent";

export async function createApikey(req: { name: string; type: ApikeyType; agentIds?: string[] }) {
  const res = await apiFetch("/api/apikeys", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
  return res.json();
}

export async function deleteApikey(id: string) {
  const res = await apiFetch(`/api/apikeys/${id}`, { method: "DELETE" });
  return res.json();
}

export async function rotateApikey(id: string) {
  const res = await apiFetch(`/api/apikeys/${id}/rotate`, { method: "POST" });
  return res.json();
}

export async function setApikeyAgents(id: string, agentIds: string[]) {
  const res = await apiFetch(`/api/apikeys/${id}/agents`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ agentIds }),
  });
  return res.json();
}

// Scoped providers + channels

export type ScopeName = "system" | "user" | "agent";

export interface ProviderRow {
  id: string;
  scope: ScopeName;
  scopeId: string;
  name: string;
  apiBase?: string;
  apiKey?: string;       // masked on read
  apiType?: string;
  authType?: string;
  models?: ModelEntry[];
  updatedAt?: string;
}

export interface ChannelRow {
  id: string;
  scope: ScopeName;
  scopeId: string;
  type: string;
  enabled: boolean;
  botToken?: string;     // masked on read
  appToken?: string;
  credentialKey?: string;
  updatedAt?: string;
}

export async function listProviders(scope?: ScopeName, scopeId?: string) {
  const params = new URLSearchParams();
  if (scope) params.set("scope", scope);
  if (scopeId) params.set("scopeId", scopeId);
  const qs = params.toString();
  const url = "/api/providers" + (qs ? `?${qs}` : "");
  const res = await apiFetch(url);
  return res.json();
}

export async function createProvider(req: {
  scope: ScopeName;
  scopeId: string;
  name: string;
  apiBase?: string;
  apiKey?: string;
  apiType?: string;
  authType?: string;
  models?: ModelEntry[];
}) {
  const res = await apiFetch("/api/providers", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
  return res.json();
}

export async function updateProvider(id: string, req: Partial<ProviderRow>) {
  const res = await apiFetch(`/api/providers/${id}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
  return res.json();
}

export async function deleteProvider(id: string) {
  const res = await apiFetch(`/api/providers/${id}`, { method: "DELETE" });
  return res.json();
}

// testStoredProvider hits the saved provider row server-side using its
// own apiKey, so the Edit dialog can verify a model id without forcing
// the user to re-paste the secret. The backend never returns unmasked
// keys to the browser, so this is the only way to test from edit mode.
//
// Non-secret overrides (apiBase / apiType / authType) are passed through
// when the user has edited them in the form — the saved row's values are
// only used as fallback. Without this, editing just the URL and clicking
// Test would silently re-ping the old saved URL and report green.
export async function testStoredProvider(
  providerId: string,
  model: string,
  overrides?: { apiBase?: string; apiType?: string; authType?: string },
): Promise<{ ok: boolean; error?: string }> {
  const res = await apiFetch(`/api/providers/${providerId}/test`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ model, ...(overrides ?? {}) }),
  });
  return res.json();
}

export async function listScopedChannels(scope?: ScopeName, scopeId?: string) {
  const params = new URLSearchParams();
  if (scope) params.set("scope", scope);
  if (scopeId) params.set("scopeId", scopeId);
  const qs = params.toString();
  const url = "/api/scoped-channels" + (qs ? `?${qs}` : "");
  const res = await apiFetch(url);
  return res.json();
}

export async function createScopedChannel(req: {
  scope: ScopeName;
  scopeId: string;
  type: string;
  enabled: boolean;
  botToken?: string;
  appToken?: string;
  credentialKey?: string;
}) {
  const res = await apiFetch("/api/scoped-channels", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
  return res.json();
}

export async function updateScopedChannel(id: string, req: Partial<ChannelRow>) {
  const res = await apiFetch(`/api/scoped-channels/${id}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
  return res.json();
}

export async function deleteScopedChannel(id: string) {
  const res = await apiFetch(`/api/scoped-channels/${id}`, { method: "DELETE" });
  return res.json();
}

// Status
export async function getStatus(): Promise<StatusResponse> {
  const res = await apiFetch("/api/status");
  return res.json();
}

// Provider
export async function testProvider(config: { apiBase: string; apiKey: string; model: string; apiType?: string; authType?: string }) {
  const res = await apiFetch("/api/test-provider", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(config),
  });
  return res.json();
}

// Config — persisted system_settings block (super_admin only).
export async function saveConfig(config: Record<string, unknown>) {
  const res = await apiFetch("/api/config", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(config),
  });
  return res.json();
}

export async function getConfig(configScope?: "user" | "system"): Promise<ConfigResponse> {
  const scopeQuery = configScope ? `?scope=${configScope}` : "";
  const res = await apiFetch(`/api/config${scopeQuery}`);
  return res.json();
}

export async function updateConfig(
  config: Record<string, unknown>,
  configScope?: "user" | "system",
) {
  const scopeQuery = configScope ? `?scope=${configScope}` : "";
  const res = await apiFetch(`/api/config${scopeQuery}`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(config),
  });
  return res.json();
}

// Workspace files listing — used to diff a turn's outputs so the chat
// UI can surface produced files under the final reply.
export interface WorkspaceFile {
  path: string;
  size: number;
  modTime: number;
}

// revealLogs opens the gateway's log directory in the operator's file
// browser. Super_admin and self-hosted only.
export async function revealLogs(): Promise<{ ok: boolean; path?: string; error?: string }> {
  const res = await apiFetch("/api/admin/logs/reveal", { method: "POST" });
  const data = await res.json().catch(() => ({}));
  return res.ok ? { ok: true, path: data.path } : { ok: false, error: data.error || `HTTP ${res.status}` };
}

// revealAgentWorkspace opens the workspace folder for this scope in
// the operator's native file browser (Finder/Explorer/xdg-open).
// Self-hosted only — hosted deployments 403; the UI hides the
// trigger button so callers shouldn't normally hit that path. One
// of sessionId/projectId scopes the reveal: pass sessionId for a
// chat, projectId for the project landing page, neither for the
// agent root (admin browser).
export async function revealAgentWorkspace(
  agentId: string,
  sessionId?: string,
  projectId?: string,
): Promise<{ ok: boolean; path?: string; error?: string }> {
  const params = new URLSearchParams();
  if (sessionId) params.set("sessionId", sessionId);
  if (projectId) params.set("projectId", projectId);
  const qs = params.toString();
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/workspace/reveal${qs ? "?" + qs : ""}`,
    { method: "POST" },
  );
  const data = await res.json().catch(() => ({}));
  if (!res.ok) {
    return { ok: false, error: (data.error as string) || `HTTP ${res.status}` };
  }
  return { ok: true, path: data.path as string };
}

export async function listAgentFiles(
  agentId: string,
  sessionId?: string,
  projectId?: string,
): Promise<WorkspaceFile[]> {
  // sessionId scopes to a single chat; projectId (used on the project
  // landing page when no chat is selected) scopes to the whole project
  // tree (every chat under it + root-level shared files). Caller passes
  // one or the other — both empty means agent-wide (admin browser).
  const params = new URLSearchParams();
  if (sessionId) params.set("sessionId", sessionId);
  if (projectId) params.set("projectId", projectId);
  const qs = params.toString();
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/files${qs ? "?" + qs : ""}`,
  );
  if (!res.ok) return [];
  const data = await res.json();
  return (data.files || []) as WorkspaceFile[];
}

// getScopePreview returns the live dev-server preview for the current chat
// scope (sessionId for a loose chat, projectId for a project), or status
// "none" when nothing is running. Backs the workspace panel's "open
// preview" entry.
export interface ScopePreview {
  previewUrl?: string;
  status: string; // none|scaffolding|starting|running|sleeping|crashed
}
export async function getScopePreview(
  agentId: string,
  sessionId?: string,
  projectId?: string,
): Promise<ScopePreview> {
  const params = new URLSearchParams();
  if (sessionId) params.set("sessionId", sessionId);
  if (projectId) params.set("projectId", projectId);
  const qs = params.toString();
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/preview${qs ? "?" + qs : ""}`,
  );
  if (!res.ok) return { status: "none" };
  const data = await res.json().catch(() => ({ status: "none" }));
  return { previewUrl: data.previewUrl as string | undefined, status: (data.status as string) || "none" };
}

// getScopePreviewLogs tails the build/dev log for the current chat scope.
// The preview panel polls it while the app is scaffolding so the user sees
// the live pnpm-install output instead of an opaque spinner. Returns "" when
// there's nothing yet (no runtime, or the scaffold hasn't written a line).
export async function getScopePreviewLogs(
  agentId: string,
  sessionId?: string,
  projectId?: string,
  tail = 400,
): Promise<string> {
  const params = new URLSearchParams();
  if (sessionId) params.set("sessionId", sessionId);
  if (projectId) params.set("projectId", projectId);
  if (tail > 0) params.set("tail", String(tail));
  const qs = params.toString();
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/preview/logs${qs ? "?" + qs : ""}`,
  );
  if (!res.ok) return "";
  const data = await res.json().catch(() => ({ logs: "" }));
  return (data.logs as string) || "";
}

// getChangedFiles returns only the files the agent created/modified vs the
// template baseline (git diff in the running app). `available` is false when
// there's no live runtime/baseline — the caller then lists all files.
export async function getChangedFiles(
  agentId: string,
  sessionId?: string,
  projectId?: string,
): Promise<{ files: WorkspaceFile[]; available: boolean }> {
  const params = new URLSearchParams();
  if (sessionId) params.set("sessionId", sessionId);
  if (projectId) params.set("projectId", projectId);
  const qs = params.toString();
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/changed-files${qs ? "?" + qs : ""}`,
  );
  if (!res.ok) return { files: [], available: false };
  const data = await res.json().catch(() => ({ files: [], available: false }));
  return { files: (data.files || []) as WorkspaceFile[], available: !!data.available };
}

export async function getAgentKnowledgeFile(
  agentId: string,
  storedName: string,
): Promise<{ name: string; storedName: string; path: string; content: string; size: number; hash?: string }> {
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/knowledge-files/${encodeURIComponent(storedName)}`,
  );
  if (!res.ok) throw new Error(`knowledge file failed: ${res.status}`);
  return (await res.json()) as { name: string; storedName: string; path: string; content: string; size: number; hash?: string };
}

// Chat
export interface ChatHistoryMessage {
  role: "user" | "assistant" | "tool";
  content?: string;
  toolCalls?: { id: string; name: string; arguments: string }[];
  name?: string;
  toolCallId?: string;
  // For role==="tool" this carries the sandbox flag etc.; for
  // role==="assistant" it can carry iterationCapReached / iterationCapValue
  // so the chat UI can badge the bubble on history reload.
  metadata?: ToolResultMetadata;
  // Set on user-role messages whose original turn carried image
  // attachments. The chat UI renders these as inline thumbnails on
  // bubbles loaded from history.
  imageUrls?: string[];
  attachments?: Array<{ url: string; name: string }>;
  // Populated for user turns that arrived via an IM bridge (Discord,
  // Telegram, ...). The chat panel renders an avatar + nickname header
  // on each such bubble so the agent owner can see who they're looking
  // at. None of these reach the LLM — they live on Message.Metadata
  // and are stripped from the persisted Content too.
  senderName?: string;
  senderAvatarUrl?: string;
  senderId?: string;
  senderChannel?: string;
  timestamp?: number;
  groupTurnId?: string;
  // A private message from another agent (message_agent) that started
  // this turn; rendered as a "received privately from …" card.
  privateFrom?: PrivateSource;
}

// PrivateSource is where a private message came from: a group chat that
// sent it to the human, or another agent (with its original request).
export interface PrivateSource {
  kind: "group" | "agent";
  id: string;
  name: string;
  content?: string;
}

export interface TodoItem {
  text: string;
  done: boolean;
}

export interface TodoState {
  items: TodoItem[];
  raw: string;
}

// getChatTodo fetches the per-session todo.md the agent maintains.
// Returns {items: [], raw: ""} when no file exists yet (fresh session
// or a turn that didn't use the todo convention) — caller should hide
// the panel in that case.
export async function getChatTodo(agentId: string, sessionId: string): Promise<TodoState> {
  if (!agentId || !sessionId) return { items: [], raw: "" };
  const res = await apiFetch(
    `/api/chat/todo?agentId=${encodeURIComponent(agentId)}&sessionId=${encodeURIComponent(sessionId)}`,
  );
  if (!res.ok) return { items: [], raw: "" };
  const data = await res.json().catch(() => ({}));
  return {
    items: Array.isArray(data?.items) ? data.items : [],
    raw: typeof data?.raw === "string" ? data.raw : "",
  };
}

export async function getChatHistory(agentId: string, sessionId: string): Promise<ChatHistoryMessage[]> {
  const res = await apiFetch(`/api/chat/history?agentId=${encodeURIComponent(agentId)}&sessionId=${encodeURIComponent(sessionId)}`);
  if (!res.ok) return [];
  const data = await res.json();
  // Backend wraps in { history: [...] }; older shape was a raw array.
  if (Array.isArray(data?.history)) return data.history;
  return Array.isArray(data) ? data : [];
}

// ChatHistoryWithCursor returns the same history list plus the latest
// chat_events.seq for this session — the resume cursor that the
// subscribe SSE wants. Use this when mounting the chat panel; the
// cursor is fed into /api/chat/subscribe?since=N so a freshly reloaded
// page picks up any in-flight turn that's still streaming on the
// server.
export interface ChatHistoryResult {
  history: ChatHistoryMessage[];
  latestEventSeq: number; // -1 when there's nothing logged yet
  historyStart: number;
  hasMoreHistory: boolean;
}

export async function getChatHistoryWithCursor(
  agentId: string,
  sessionId: string,
  options: { limit?: number; before?: number } = {},
): Promise<ChatHistoryResult> {
  const params = new URLSearchParams({ agentId, sessionId });
  if (options.limit && options.limit > 0) params.set("limit", String(options.limit));
  if (typeof options.before === "number") params.set("before", String(options.before));
  const res = await apiFetch(`/api/chat/history?${params.toString()}`);
  if (!res.ok) {
    return { history: [], latestEventSeq: -1, historyStart: 0, hasMoreHistory: false };
  }
  const data = await res.json();
  const history: ChatHistoryMessage[] = Array.isArray(data?.history)
    ? data.history
    : Array.isArray(data) ? data : [];
  const seqRaw = data?.latestEventSeq;
  const latestEventSeq = typeof seqRaw === "number" ? seqRaw : -1;
  const historyStart = typeof data?.historyStart === "number" ? data.historyStart : 0;
  const hasMoreHistory = data?.hasMoreHistory === true;
  return { history, latestEventSeq, historyStart, hasMoreHistory };
}

export interface ChatSessionEntry {
  status?: "running" | "completed" | "stopped" | "failed";
  id: string;
  // channel/accountId/chatId let the sidebar render a per-channel icon
  // and the chats page tell apart "the same agent's wechat thread vs
  // its web thread". Empty channel means "legacy row that escaped the
  // backfill" — falls back to web styling on the UI side.
  channel?: string;
  accountId?: string;
  chatId?: string;
  // projectId groups this chat under a per-(user, agent) project.
  // Empty = loose chat (rendered in the flat Chats section).
  projectId?: string;
  title?: string;
  preview: string;
  // The opening preview remains the conversation's default title; these
  // fields power contact rows with the actual latest exchange instead.
  lastMessage?: string;
  lastMessageAt?: number;
  thumbnailUrl?: string;
  createdAt?: number;
  updatedAt?: number;
}

export interface ProjectEntry {
  id: string;
  name: string;
  description?: string;
  createdAt?: string;
  updatedAt?: string;
}

export async function listProjects(agentId: string): Promise<ProjectEntry[]> {
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/projects`,
  );
  if (!res.ok) return [];
  const data = await res.json();
  return Array.isArray(data?.projects) ? data.projects : [];
}

export async function createProject(
  agentId: string,
  req: { name: string; description?: string },
): Promise<ProjectEntry | { error: string }> {
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/projects`,
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(req),
    },
  );
  return res.json();
}

export async function updateProject(
  agentId: string,
  projectId: string,
  req: { name?: string; description?: string },
): Promise<ProjectEntry | { error: string }> {
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/projects/${encodeURIComponent(projectId)}`,
    {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(req),
    },
  );
  return res.json();
}

// deleteProject returns a structured shape because the server replies
// 409 when the project still owns chats — surface sessionCount so the
// caller can render a useful prompt instead of just "delete failed".
export async function deleteProject(
  agentId: string,
  projectId: string,
): Promise<{ ok?: boolean; error?: string; sessionCount?: number }> {
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/projects/${encodeURIComponent(projectId)}`,
    { method: "DELETE" },
  );
  return res.json();
}


// AdminChatSessionEntry extends ChatSessionEntry with the (user, agent)
// ownership info needed to render a cross-tenant Chats listing — agent
// name + owner display fields, joined server-side so the client doesn't
// fan out per-agent. Backed by GET /api/admin/chats (super_admin only).
export interface AdminChatSessionEntry extends ChatSessionEntry {
  agentId: string;
  agentName?: string;
  userId: string;
  ownerUsername?: string;
  ownerDisplayName?: string;
  ownerEmail?: string;
}

export async function adminListChats(): Promise<AdminChatSessionEntry[]> {
  const res = await apiFetch("/api/admin/chats");
  if (!res.ok) return [];
  const data = await res.json();
  return Array.isArray(data?.sessions) ? data.sessions : [];
}

export async function getChatSessions(agentId: string): Promise<ChatSessionEntry[]> {
  const res = await apiFetch(`/api/chat/sessions?agentId=${encodeURIComponent(agentId)}`);
  if (!res.ok) return [];
  const data = await res.json();
  // Backend wraps the list in { sessions: [...] }. Tolerate raw array
  // shape too in case an older deployment is still around.
  if (Array.isArray(data?.sessions)) return data.sessions;
  return Array.isArray(data) ? data : [];
}

export async function renameChatSession(agentId: string, sessionId: string, title: string) {
  const res = await apiFetch(`/api/chat/sessions/${encodeURIComponent(sessionId)}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ agentId, title }),
  });
  return res.json();
}

export async function deleteChatSession(agentId: string, sessionId: string) {
  const res = await apiFetch(
    `/api/chat/sessions/${encodeURIComponent(sessionId)}?agentId=${encodeURIComponent(agentId)}`,
    { method: "DELETE" },
  );
  return res.json();
}

// moveChatSessionToProject reassigns a chat to a project (or detaches
// it back to the loose-chat list when projectId is ""). Backs the
// sidebar drag-and-drop affordance. Returns { ok } on success;
// { error, code? } on failure — code="destination_exists" when the
// target workspace dir already has files (defensive 409).
export async function moveChatSessionToProject(
  agentId: string,
  sessionId: string,
  projectId: string,
): Promise<{ ok?: boolean; error?: string; code?: string }> {
  const res = await apiFetch(
    `/api/chat/sessions/${encodeURIComponent(sessionId)}/project`,
    {
      method: "PATCH",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ agentId, projectId }),
    },
  );
  return res.json();
}

export async function sendChat(agentId: string, sessionId: string, message: string): Promise<{ response: string }> {
  const res = await apiFetch("/api/chat", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ agentId, sessionId, message }),
  });
  return res.json();
}

// steerChat buffers a message into an in-flight turn for the session.
// Resolves true when the server folded it into a running turn (200),
// false when no turn is active (409) — caller should then fall back to
// a normal sendChatStream. Throws only on unexpected/transport errors.
export async function steerChat(
  agentId: string,
  sessionId: string,
  message: string,
  projectId?: string,
): Promise<boolean> {
  const res = await apiFetch("/api/chat/steer", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      agentId,
      sessionId,
      projectId: projectId || undefined,
      message,
    }),
  });
  if (res.status === 409) return false;
  if (!res.ok) throw new Error(`steer failed: ${res.status}`);
  const data = await res.json().catch(() => ({}));
  return data?.buffered === true;
}

export interface ToolResultMetadata {
  sandbox?: boolean;
  // A connect / access card the connectors tool put in the conversation.
  connectorRequest?: { id: string; connector: string; title: string; kind: "connect" | "reconnect" | "access" };
  // Assistant message delivered privately to the human from a group.
  privateFrom?: PrivateSource;
  knowledgeSources?: KnowledgeSource[];
  // Stamped on the forced-final-delivery assistant message that the
  // backend emits when the per-turn tool-iteration cap was hit. Lets the
  // UI surface a small badge so the user knows the answer was synthesized
  // under-budget and may be incomplete.
  iterationCapReached?: boolean;
  iterationCapValue?: number;
  // Why the tool loop was cut off: "cap" (budget used up) or "loop"
  // (kept repeating an identical call after a warning). Absent = "cap".
  iterationStopReason?: "cap" | "loop";
  // Stamped on assistant messages produced by plan mode (composer toggle).
  // The bubble is a plan, not an execution result — UI shows a distinct
  // badge so the user knows to review it and reply with "go" (or edits).
  planMode?: boolean;
}

export interface KnowledgeSource {
  id: string;
  file: string;
  path: string;
  chunk?: number;
  score?: string;
}

export interface ChatStreamEvent {
  type:
    | "content"
    | "content_delta"
    | "tool_call"
    | "tool_result"
    | "steer"
    | "error"
    | "done"
    | "subagent_progress"
    | "local_agent"
    | "status";
  // Per-session monotonic sequence assigned by chat_events. Lets the
  // chat page dedupe events arriving on both the active POST stream
  // and the parallel /api/chat/subscribe SSE connection. -1 means
  // "not assigned" (legacy / pre-persist code path).
  //
  // content_delta is intentionally NOT persisted (would generate 100+
  // rows per turn for no replay value — the trailing `content` event
  // carries the full final text). So content_delta always arrives
  // with seq=-1; the panel must accept it without dedup.
  seq?: number;
  data?: {
    content?: string;
    // delta is the incremental text appended to the in-flight
    // assistant bubble for content_delta events.
    delta?: string;
    id?: string;
    name?: string;
    arguments?: string;
    result?: string;
    code?: string;
    message?: string;
    metadata?: ToolResultMetadata;
    // subagent_progress payload — only populated when type === "subagent_progress".
    iteration?: number;
    max?: number;
    phase?: "thinking" | "running" | "final-delivery" | "done" | "retrying" | "wrap_up";
    tools?: string[];
    // status payload (type === "status", phase "retrying"): the model call
    // failed and the backend is retrying it.
    attempt?: number;
    maxAttempts?: number;
    // local_agent payload: run_local_agent on the person's computer.
    kind?: "progress" | "approval" | "approval_resolved" | "done";
    agent?: string;
    machine?: string;
    text?: string;
    decision?: string;
    error?: string;
  };
}

export interface TeamChatStreamEvent extends ChatStreamEvent {
  agentId?: string;
}

export async function sendChatStream(
  agentId: string,
  sessionId: string,
  message: string,
  onEvent: (evt: ChatStreamEvent) => void,
  signal?: AbortSignal,
  imageUrls?: string[],
  // projectId, when set, is the "this chat belongs to project X" hint
  // the URL carries (`?project=<pid>`) before any session row exists.
  // Server stamps it on the first SaveSession; subsequent turns ignore
  // it (the row is authoritative).
  projectId?: string,
  // params is a free-form blob the backend forwards as
  // bus.InboundMessage.Params. The agent loop reads recognized keys
  // (planMode etc.) directly; unrecognized keys land in a "Client
  // Parameters" system message via renderClientParams.
  params?: Record<string, unknown>,
): Promise<void> {
  const res = await apiFetch("/api/chat/stream", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      agentId,
      sessionId,
      projectId: projectId || undefined,
      message,
      imageUrls: imageUrls ?? [],
      params: params && Object.keys(params).length > 0 ? params : undefined,
    }),
    signal,
  });
  if (!res.ok) {
    let msg = `stream failed: ${res.status}`;
    try {
      const data = await res.json();
      if (data?.error) msg = String(data.error);
    } catch { /* non-JSON body — keep status fallback */ }
    throw new Error(msg);
  }
  const contentType = res.headers.get("content-type") || "";
  if (contentType && !contentType.includes("text/event-stream")) {
    let msg = "stream failed: unexpected response";
    try {
      const body = await res.text();
      if (body) {
        try {
          const data = JSON.parse(body);
          msg = String(data?.error || data?.message || msg);
        } catch {
          msg = body.slice(0, 240);
        }
      }
    } catch { /* keep fallback */ }
    throw new Error(msg);
  }
  if (!res.body) throw new Error("stream failed: no body");

  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";
  let sawEvent = false;

  // Reader loop exits on either an explicit {type:"done"} event from the
  // server or a clean stream end (done flag from getReader). We tear down
  // early on "done" so any trailing bytes that may have been queued behind
  // the final flush don't get re-parsed and surfaced as spurious errors.
  let finished = false;
  while (!finished) {
    const { done, value } = await reader.read();
    if (done) break;
    buffer += decoder.decode(value, { stream: true });

    const lines = buffer.split("\n");
    buffer = lines.pop() || "";

    for (const line of lines) {
      if (!line.startsWith("data: ")) continue;
      try {
        const evt = JSON.parse(line.slice(6)) as ChatStreamEvent;
        sawEvent = true;
        onEvent(evt);
        if (evt.type === "done") {
          finished = true;
        }
      } catch {
        throw new Error("stream failed: malformed event from server");
      }
    }
  }
  try { await reader.cancel(); } catch { /* ignore */ }
  if (!sawEvent) {
    throw new Error("stream ended without any response from the server");
  }
}

export interface TeamMessage {
  id: string;
  role: "user" | "agent" | "status" | "tool";
  imageUrls?: string[];
  attachments?: Array<{ url: string; name: string }>;
  content: string;
  timestamp: number;
  agentId?: string;
  groupTurnId?: string;
  // Envelopes of private messages the member sent with this message; the
  // body reaches only the recipient (or the human's direct chat).
  deliveries?: TeamDelivery[];
}

export interface TeamDelivery {
  id: string;
  recipientId: string;
  recipientName: string;
  intent?: string;
  session?: string;
}

export interface TeamTopic {
  phase?: string;
  phaseDetail?: { kind: string; name?: string; attempt?: number; total?: number };
  rounds?: number;
  limited?: boolean;
  sessionId: string;
  turnId?: string;
  title: string;
  // Latest message ("Name: text"); only on topic listings.
  preview?: string;
  status: "idle" | "running" | "completed" | "stopped" | "failed";
  updatedAt: number;
  activeAgents: string[];
}

export interface TeamRun extends TeamTopic { messages: TeamMessage[]; completeHistory?: boolean }

async function teamRequest<T>(path: string, init?: RequestInit): Promise<T> {
  const response = await apiFetch(path, init);
  const body = await response.json();
  if (!response.ok) throw new Error(body.error || `Group request failed: ${response.status}`);
  return body as T;
}

export function getTeamTopics(teamId: string) {
  return teamRequest<{ topics: TeamTopic[] }>(`/api/chat/team/topics?${new URLSearchParams({ teamId })}`);
}
export async function getTeamRun(teamId: string, sessionId: string): Promise<{ run: TeamRun | null; deleted?: boolean }> {
  const response = await apiFetch(`/api/chat/team/run?${new URLSearchParams({ teamId, sessionId })}`);
  const body = await response.json();
  if (response.status === 410 && body.code === "team_topic_deleted") return { run: null, deleted: true };
  if (!response.ok) throw new Error(body.error || `Group request failed: ${response.status}`);
  return body;
}
export function startTeamRun(teamId: string, sessionId: string, message: string, imageUrls: string[] = [], attachments: Array<{ url: string; name: string }> = []) {
  return teamRequest<TeamRun>("/api/chat/team/run", {
    method: "POST", headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ teamId, sessionId, message, imageUrls, attachments }),
  });
}
export function stopTeamRun(teamId: string, sessionId: string) {
  return teamRequest<{ ok: boolean }>(`/api/chat/team/stop?${new URLSearchParams({ teamId, sessionId })}`, { method: "POST" });
}

// Team chat uses the same SSE event vocabulary as one-to-one chat, with
// agentId on each member event so the UI can keep simultaneous identities
// visually separate. The final team-level done event has no agentId.
export async function sendTeamChatStream(
  teamId: string,
  sessionId: string,
  members: Array<{ agentId: string; sessionId?: string }>,
  message: string,
  onEvent: (evt: TeamChatStreamEvent) => void,
  signal?: AbortSignal,
): Promise<void> {
  const res = await apiFetch("/api/chat/team/stream", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ teamId, sessionId, members, message }),
    signal,
  });
  if (!res.ok) {
    let msg = `team stream failed: ${res.status}`;
    try {
      const data = await res.json();
      if (data?.error) msg = String(data.error);
    } catch { /* keep the status fallback */ }
    throw new Error(msg);
  }
  if (!res.body) throw new Error("team stream failed: no body");

  const reader = res.body.getReader();
  const decoder = new TextDecoder();
  let buffer = "";
  let sawEvent = false;
  let finished = false;
  while (!finished) {
    const { done, value } = await reader.read();
    if (done) break;
    buffer += decoder.decode(value, { stream: true });
    const lines = buffer.split("\n");
    buffer = lines.pop() || "";
    for (const line of lines) {
      if (!line.startsWith("data: ")) continue;
      try {
        const event = JSON.parse(line.slice(6)) as TeamChatStreamEvent;
        sawEvent = true;
        onEvent(event);
        if (event.type === "done" && !event.agentId) finished = true;
      } catch {
        throw new Error("team stream failed: malformed event from server");
      }
    }
  }
  try { await reader.cancel(); } catch { /* ignore */ }
  if (!sawEvent) throw new Error("team stream ended without a response");
}

export interface UploadedFile {
  path: string;
  size: number;
}

export async function uploadAgentFiles(
  agentId: string,
  sessionId: string,
  files: File[],
  // projectId places the first upload of a new chat started in a project
  // (the session doesn't exist yet, so the server can't look it up).
  projectId?: string,
): Promise<UploadedFile[]> {
  const fd = new FormData();
  for (const f of files) fd.append("file", f, f.name);
  const params = new URLSearchParams();
  if (sessionId) params.set("sessionId", sessionId);
  if (projectId) params.set("projectId", projectId);
  const qs = params.toString() ? `?${params}` : "";
  const res = await apiFetch(`/api/agents/${encodeURIComponent(agentId)}/files${qs}`, {
    method: "POST",
    body: fd,
  });
  if (!res.ok) throw new Error(`upload failed: ${res.status}`);
  const data = await res.json();
  return (data.files || []) as UploadedFile[];
}

// Agents
export async function getAgents(): Promise<AgentDetail[]> {
  const res = await apiFetch("/api/agents");
  if (!res.ok) {
    // 401 etc. return a JSON error envelope — throw so callers fall back
    // to [] instead of crashing on .map of a non-array.
    throw new Error(`getAgents failed: ${res.status}`);
  }
  const data = await res.json();
  // Backend returns { agents: [...] }. Tolerate raw array too in case an
  // older handler is still around.
  if (Array.isArray(data?.agents)) return data.agents as AgentDetail[];
  return Array.isArray(data) ? (data as AgentDetail[]) : [];
}

// Single-agent detail. Falls back through the same permission rules as
// the rest of /api/agents/{id} — owner or super_admin can fetch. Used
// by the chat header to resolve a name when the agent isn't in the
// caller's own list (admin viewing another user's agent).
export async function getAgent(id: string): Promise<AgentDetail | null> {
  const res = await apiFetch(`/api/agents/${encodeURIComponent(id)}`);
  if (!res.ok) return null;
  const data = await res.json();
  return (data?.agent as AgentDetail) || null;
}

// getAgentStatus surfaces the raw HTTP status alongside the agent so
// callers can branch on 403 (forbidden — not the owner, not public)
// vs 404 (no such agent) vs success. The plain getAgent() collapses
// every failure to null, which the chat page can't tell apart.
export async function getAgentStatus(
  id: string,
): Promise<{ status: number; agent: AgentDetail | null }> {
  const res = await apiFetch(`/api/agents/${encodeURIComponent(id)}`);
  if (!res.ok) return { status: res.status, agent: null };
  const data = await res.json();
  return { status: res.status, agent: (data?.agent as AgentDetail) || null };
}

// AgentRegisteredTool is what /api/agents/{id}/tools/registered returns
// per tool: name (the canonical identifier the allowlist uses),
// description (one-liner for the picker UI), and source (where the tool
// came from: builtin / mcp / plugin). Stable order is guaranteed by the
// backend so dashboard renders are deterministic.
export interface AgentRegisteredTool {
  name: string;
  description: string;
  source: "builtin" | "mcp" | "plugin" | string;
}

// listAgentRegisteredTools fetches the live tool registry for an agent.
// Drives the Tools tab's allowlist checkbox picker so operators can
// click rather than type names from memory. Returns null on auth failure
// or when the agent isn't loaded (the backend 404s in that case).
export async function listAgentRegisteredTools(
  id: string,
): Promise<AgentRegisteredTool[] | null> {
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(id)}/tools/registered`,
  );
  if (!res.ok) return null;
  const data = await res.json();
  return (data?.tools as AgentRegisteredTool[]) || [];
}

export async function createAgent(agent: Partial<AgentDetail>) {
  const res = await apiFetch("/api/agents", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(agent),
  });
  return res.json();
}

export interface AgentSkillsConfig {
  disabled?: string[];
  alwaysLoad?: string[];
}

// The backend accepts model / soul / skills / providers on update.
// `AgentDetail.skills` is a flat string[] (legacy), but per-agent skills
// config is really { disabled, alwaysLoad } — use an explicit payload
// type so the two shapes don't collide in the type system.
export interface AgentUpdatePayload {
  name?: string;
  description?: string;
  model?: string;
  soul?: string;
  skills?: AgentSkillsConfig;
  // Whole-map replace: omit to leave providers untouched, send {} to
  // clear them, or send the full desired map to replace.
  providers?: Record<string, ProviderData>;
  // Toggle the "anyone with the link can chat" gate. Omit to leave the
  // current value alone.
  isPublic?: boolean;
  // Toggle whether chatters using this agent inherit the owner's
  // model + provider configuration. Omit to leave unchanged.
  shareModelConfig?: boolean;
  // PromptMode selects how heavily the framework system prompt
  // participates: "agent" (full, default), "chatbot" (slim — drops
  // task-delegation / tool-use discipline / workspace-update so
  // companion / role-play personas stay in character), "customize"
  // (only the date anchor + bootstrap files — author writes the whole
  // system prompt themselves via SOUL.md / IDENTITY.md). Pass "" to clear.
  promptMode?: "" | "agent" | "chatbot" | "customize";
  // Multi-bubble per-agent override (applies to web and all IM channels).
  // Tri-state: omit to leave the saved value alone; pass true/false to
  // set explicit; pass `splitRepliesReset: true` to delete the override
  // so default behavior (single bubble) applies.
  splitReplies?: boolean;
  splitRepliesReset?: boolean;
  // Auto-persist per-agent override. Same tri-state semantics as
  // splitReplies. When true, every N turns the runtime runs a small
  // LLM call that distills the conversation into USER.md (chatter
  // profile) and MEMORY.md (long-term facts) — see Agent.autoPersist.
  autoPersist?: boolean;
  autoPersistReset?: boolean;
  // Shared identity across channels. When true, all channels bound
  // to this agent use the owner's user_id as chatter so sessions
  // and memory are shared across web + IM channels.
  sharedIdentity?: boolean;
  // Per-agent plugin enable overrides (patch semantics — keys not in
  // the map are preserved). Pass pluginsReset:true to clear ALL
  // per-agent overrides and fall back to system-wide enable state.
  plugins?: Record<string, boolean>;
  pluginsReset?: boolean;
  // MCP servers whole-map replace. Omit to leave untouched, send {}
  // to clear, or send the full desired map to replace.
  mcpServers?: Record<string, MCPServerConfig>;
  mcpServersReset?: boolean;
}

export async function updateAgent(id: string, agent: AgentUpdatePayload) {
  const res = await apiFetch(`/api/agents/${id}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(agent),
  });
  return res.json();
}

// HookPlugin is the metadata shape returned by /api/plugins/hook —
// read-only listing of hook-type plugins available on this install.
// Operators pick which to enable per-agent on the Context page.
export interface HookPlugin {
  id: string;
  name?: string;
  description?: string;
  version?: string;
}

export async function listHookPlugins(): Promise<HookPlugin[]> {
  try {
    const res = await apiFetch("/api/plugins/hook");
    if (!res.ok) return [];
    return (await res.json()) as HookPlugin[];
  } catch {
    return [];
  }
}

export interface MCPServerConfig {
  type: "http" | "stdio";
  url?: string;
  headers?: Record<string, string>;
  command?: string;
  args?: string[];
  env?: Record<string, string>;
}

export interface AgentFileConfig {
  model?: string;
  maxTokens?: number;
  temperature?: number;
  maxToolIterations?: number;
  workspace?: string;
  skills?: AgentSkillsConfig;
  providers?: Record<string, ProviderData>;
  mcpServers?: Record<string, MCPServerConfig>;
}

// Fetch the raw agent.json for one agent (per-agent overrides only — not
// the merged/resolved config). Used by the per-agent Models and Skills
// admin pages.
export async function getAgentConfig(id: string): Promise<AgentFileConfig> {
  const res = await apiFetch(`/api/agents/${id}/config`);
  return res.json();
}

export async function deleteAgent(id: string) {
  const res = await apiFetch(`/api/agents/${id}`, {
    method: "DELETE",
  });
  const body = await res.json().catch(() => ({}));
  if (!res.ok || body?.ok === false) {
    throw new Error(body?.error || `Delete failed (${res.status})`);
  }
  return body;
}

// Skills
// getSkills lists the global skills, or with scope "user" the skills the
// caller's conversations use: their own (source "mine"), then the
// product's and the global ones, one per name.
export async function getSkills(scope?: "user"): Promise<SkillInfo[]> {
  const res = await apiFetch(scope === "user" ? "/api/skills?scope=user" : "/api/skills");
  return res.json();
}

export async function deleteSkill(name: string, scope?: "user") {
  const qs = scope === "user" ? "?scope=user" : "";
  const res = await apiFetch(`/api/skills/${encodeURIComponent(name)}${qs}`, {
    method: "DELETE",
  });
  return res.json();
}

// Per-agent skills: list what's installed in an agent's own home/skills dir.
// Agent-scoped skills shadow global ones with the same name.
export async function getAgentSkills(agentId: string): Promise<SkillInfo[]> {
  const res = await apiFetch(`/api/agents/${encodeURIComponent(agentId)}/skills`);
  return res.json();
}

export async function deleteAgentSkill(agentId: string, name: string) {
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/skills/${encodeURIComponent(name)}`,
    { method: "DELETE" },
  );
  return res.json();
}

// Search results use skills.sh's shape; clawhub has a different shape but the
// admin UI only wires skills.sh (primary registry). Callers that want clawhub
// go through installSkill with source="clawhub".
export interface SkillSearchResult {
  id: string;       // "<owner>/<repo>/<skillId>"
  skillId: string;  // folder name — also the slug passed to installSkill
  name: string;
  source: string;   // "<owner>/<repo>"
  installs: number;
}

export async function searchSkills(query: string): Promise<SkillSearchResult[]> {
  if (!query.trim()) return [];
  const res = await apiFetch(`/api/skills/search?source=skillssh&q=${encodeURIComponent(query)}`);
  if (!res.ok) return [];
  const data = await res.json();
  return (data.results || []) as SkillSearchResult[];
}

export interface InstallSkillRequest {
  name: string;
  source?: "skillssh" | "clawhub" | "github" | "auto";
  repo?: string;
  agent?: string;  // omit for global install (admin only)
  scope?: "user";  // install into the caller's own skills instead
}

export interface InstallSkillResponse {
  ok: boolean;
  source?: string;
  name?: string;
  version?: string;
  installedAt?: string;
  files?: number;
  error?: string;
}

export async function installSkill(req: InstallSkillRequest): Promise<InstallSkillResponse> {
  const res = await apiFetch("/api/skills/install", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(req),
  });
  return res.json();
}

// uploadSkill installs a skill from a user-supplied .zip file. The zip is
// extracted into <agent>/skills/<name>/ on the backend (or the global
// skills dir when agentId is empty — admin only). `name` overrides the
// inferred folder name; leave undefined to let the server pick (common
// top-level dir → falls back to filename without extension).
export async function uploadSkill(
  file: File,
  agentId?: string,
  name?: string,
  scope?: "user",
): Promise<InstallSkillResponse> {
  const fd = new FormData();
  fd.append("file", file, file.name);
  if (name) fd.append("name", name);
  const qs = agentId
    ? `?agent=${encodeURIComponent(agentId)}`
    : scope === "user"
      ? "?scope=user"
      : "";
  const res = await apiFetch(`/api/skills/upload${qs}`, {
    method: "POST",
    body: fd,
  });
  return res.json();
}

// --- Tools (provider-backed capabilities: web_search, image_gen, tts, ...) ---

export interface ToolProviderCatalog {
  name: string;
  label: string;
  needsKey: boolean;
  needsUrl: boolean;
  defaultEndpoint?: string;
  models: string[];
}

export interface ToolCategoryCatalog {
  name: string;
  label: string;
  providers: ToolProviderCatalog[];
}

export interface ToolProviderSettings {
  apiKey?: string;
  endpoint?: string;
  options?: Record<string, string>;
}

export interface ToolCategorySettings {
  primary?: string;
  fallbacks?: string[];
  autoFallback?: boolean;
}

export interface ToolsConfig {
  categories: ToolCategoryCatalog[];
  toolProviders: Record<string, ToolProviderSettings>;
  tools: Record<string, ToolCategorySettings>;
}

export async function getTools(): Promise<ToolsConfig> {
  const res = await apiFetch("/api/tools");
  return res.json();
}

export async function saveTools(payload: {
  toolProviders: Record<string, ToolProviderSettings>;
  tools: Record<string, ToolCategorySettings>;
}): Promise<{ ok: boolean; error?: string }> {
  const res = await apiFetch("/api/tools", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
  return res.json();
}

/** Console → Tools: the caller's own tool layer. Keys are never returned
 *  (apiKeySet says one is saved); `inherited` is what the deployment
 *  provides per category (its chain only). */
export interface MyToolsConfig {
  categories: ToolCategoryCatalog[];
  toolProviders: Record<string, { apiKeySet: boolean; endpoint?: string; options?: Record<string, string> }>;
  tools: Record<string, ToolCategorySettings>;
  inherited: Record<string, { chain: string[] }>;
}

export async function getMyTools(): Promise<MyToolsConfig> {
  const res = await apiFetch("/api/my-tools");
  if (!res.ok) throw new Error(`HTTP ${res.status}`);
  return res.json();
}

/** Replaces the caller's own layer. A category left out of `tools` uses
 *  the deployment's again; an empty apiKey keeps the saved one. */
export async function saveMyTools(payload: {
  toolProviders: Record<string, ToolProviderSettings>;
  tools: Record<string, ToolCategorySettings>;
}): Promise<{ ok: boolean; error?: string }> {
  const res = await apiFetch("/api/my-tools", {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
  return res.json();
}

// Plugins
export async function getPlugins(): Promise<PluginInfo[]> {
  const res = await apiFetch("/api/plugins");
  return res.json();
}

export async function updatePlugin(id: string, data: Partial<PluginInfo>) {
  const res = await apiFetch(`/api/plugins/${id}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(data),
  });
  return res.json();
}

// Channels
export async function getChannels(): Promise<ChannelInfo[]> {
  const res = await apiFetch("/api/channels");
  return res.json();
}

// Cron Jobs
export async function getCronJobs(): Promise<CronJobInfo[]> {
  const res = await apiFetch("/api/cron");
  return res.json();
}

export async function createCronJob(job: Partial<CronJobInfo>) {
  const res = await apiFetch("/api/cron", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(job),
  });
  return res.json();
}

export async function updateCronJob(id: string, job: Partial<CronJobInfo>) {
  const res = await apiFetch(`/api/cron/${id}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(job),
  });
  return res.json();
}

export async function deleteCronJob(id: string) {
  const res = await apiFetch(`/api/cron/${id}`, {
    method: "DELETE",
  });
  return res.json();
}

// --- Admin API: API keys ---

// APIKey is one entry returned by GET /v1/admin/apikeys. The `key` field is
// masked by the server for everyone except the create/rotate response, which
// returns the freshly-issued plaintext key under a separate `key` field.
export interface APIKey {
  id: string;
  name: string;
  key: string; // masked for list responses (e.g. "fc_abcd****wxyz")
  createdAt: string;
}

// Helper: pull a server-supplied {error} message out of a non-OK response so
// callers can surface the real reason (auth failure, duplicate id, etc.)
// instead of crashing on `.apikey` being undefined.
async function readError(res: Response, fallback: string): Promise<string> {
  try {
    const body = await res.json();
    if (body && typeof body.error === "string") return body.error;
  } catch {}
  return `${fallback} (HTTP ${res.status})`;
}

export async function listAPIKeys(): Promise<APIKey[]> {
  const res = await apiFetch("/v1/admin/apikeys");
  if (!res.ok) return [];
  const data = await res.json();
  return data.apikeys || [];
}

export async function createAPIKey(id: string, name: string): Promise<{ apikey: APIKey; key: string }> {
  const res = await apiFetch("/v1/admin/apikeys", {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ id, name }),
  });
  if (!res.ok) throw new Error(await readError(res, "create API key failed"));
  const data = await res.json();
  if (!data.apikey || !data.key) throw new Error("malformed response from server");
  return data;
}

export async function deleteAPIKey(id: string): Promise<void> {
  const res = await apiFetch(`/v1/admin/apikeys/${id}`, { method: "DELETE" });
  if (!res.ok) throw new Error(await readError(res, "delete API key failed"));
}

export async function rotateAPIKey(id: string): Promise<string> {
  const res = await apiFetch(`/v1/admin/apikeys/${id}/rotate`, { method: "POST" });
  if (!res.ok) throw new Error(await readError(res, "rotate API key failed"));
  const data = await res.json();
  if (!data.key) throw new Error("malformed response from server");
  return data.key;
}

// --- Admin API: agent ↔ apikey bindings ---

// Map of agent id → apikey id. Empty value means agent is admin-only.
export type AgentBindings = Record<string, string>;

export async function listAgentBindings(): Promise<AgentBindings> {
  const res = await apiFetch("/api/agent-bindings");
  if (!res.ok) return {};
  const data = await res.json();
  return data.bindings || {};
}

// Pass apiKeyId="" to unbind (agent returns to admin-only access).
export async function bindAgent(agentId: string, apiKeyId: string): Promise<{ ok: boolean; error?: string }> {
  const res = await apiFetch(`/api/agents/${agentId}/binding`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ apiKeyId }),
  });
  return res.json();
}

// --- Per-agent IM channels (Telegram, ...) ---

export interface AgentChannel {
  type: string;        // "telegram"
  accountId: string;   // bot username for Telegram
  botUsername?: string;
  botToken: string;    // server-masked
  enabled: boolean;
  sharedIdentity: boolean;
  updatedAt?: string;
  // Pairing: an unpaired channel answers every message with a "not
  // paired" notice until its binder sends `pairCommand` to the bot.
  paired: boolean;
  pairedName?: string;
  // The paired account may act on the host (self-hosted, agent owner's
  // own channel only).
  hostAccess: boolean;
  pairCommand?: string;       // outstanding "/pair XXXXXXXX", binder only
  pairCodeExpiresAt?: string; // RFC3339
}

// AgentCronJob mirrors store.CronJobRecord. Returned by GET
// /api/agents/{id}/cron — covers both jobs the agent scheduled itself
// via create_cron_job AND any seeded by other paths (config, future
// admin UI). lastRun / nextRun are RFC3339 strings or absent.
export interface AgentCronJob {
  id: string;
  agentId: string;
  name: string;
  type: string;        // "cron" | "interval" | "once"
  schedule: string;
  message: string;
  channel: string;
  chatId: string;
  accountId?: string;
  chatterId?: string;   // per-sender app_user / web login that created the job
  timezone: string;
  enabled: boolean;
  lastRun?: string;
  nextRun?: string;
  createdAt: string;
}

export async function listAgentCronJobs(agentId: string): Promise<AgentCronJob[]> {
  const res = await apiFetch(`/api/agents/${agentId}/cron`);
  if (!res.ok) return [];
  const data = await res.json();
  return data.jobs || [];
}

export async function deleteAgentCronJob(
  agentId: string,
  jobId: string,
): Promise<{ ok: boolean; error?: string }> {
  const res = await apiFetch(
    `/api/agents/${agentId}/cron/${encodeURIComponent(jobId)}`,
    { method: "DELETE" },
  );
  return res.json();
}

export async function toggleAgentCronJob(
  agentId: string,
  jobId: string,
  enabled: boolean,
): Promise<{ ok: boolean; job?: AgentCronJob; error?: string }> {
  const res = await apiFetch(
    `/api/agents/${agentId}/cron/${encodeURIComponent(jobId)}`,
    {
      method: "PUT",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ enabled }),
    },
  );
  return res.json();
}

export async function listAgentChannels(agentId: string): Promise<AgentChannel[]> {
  const res = await apiFetch(`/api/agents/${agentId}/channels`);
  if (!res.ok) return [];
  const data = await res.json();
  return data.channels || [];
}

export async function connectAgentTelegram(
  agentId: string,
  botToken: string,
): Promise<{ ok: boolean; botUsername?: string; error?: string }> {
  const res = await apiFetch(`/api/agents/${agentId}/channels/telegram`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ botToken }),
  });
  return res.json();
}

export async function connectAgentDiscord(
  agentId: string,
  botToken: string,
): Promise<{ ok: boolean; botUsername?: string; botUserId?: string; error?: string }> {
  const res = await apiFetch(`/api/agents/${agentId}/channels/discord`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ botToken }),
  });
  return res.json();
}

export async function connectAgentSlack(
  agentId: string,
  botToken: string,
  appToken: string,
): Promise<{ ok: boolean; teamName?: string; teamId?: string; botUserId?: string; error?: string }> {
  const res = await apiFetch(`/api/agents/${agentId}/channels/slack`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ botToken, appToken }),
  });
  return res.json();
}

export async function startAgentWeChatLogin(
  agentId: string,
): Promise<{ sessionId?: string; qrCode?: string; qrCodeImg?: string; error?: string }> {
  const res = await apiFetch(`/api/agents/${agentId}/channels/wechat/login`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({}),
  });
  return res.json();
}

export async function pollAgentWeChatLoginStatus(
  agentId: string,
  sessionId: string,
): Promise<{
  status?: "wait" | "scaned" | "confirmed" | "expired";
  connected?: boolean;
  accountId?: string;
  error?: string;
}> {
  const res = await apiFetch(
    `/api/agents/${agentId}/channels/wechat/login/status?session=${encodeURIComponent(sessionId)}`,
  );
  return res.json();
}

export type IMessageStatus = {
  available: boolean;
  fullDiskAccess?: boolean;
  binaryPath?: string;
  error?: string;
};

// iMessage is only offered when fastclaw runs on macOS and the caller is
// a platform admin; the UI hides the card otherwise.
export async function getAgentIMessageStatus(agentId: string): Promise<IMessageStatus> {
  const res = await apiFetch(`/api/agents/${agentId}/channels/imessage/status`);
  if (!res.ok) return { available: false };
  return res.json();
}

export async function connectAgentIMessage(
  agentId: string,
): Promise<{ ok?: boolean; accountId?: string; error?: string; code?: string }> {
  const res = await apiFetch(`/api/agents/${agentId}/channels/imessage`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({}),
  });
  return res.json();
}

export async function connectAgentLINE(
  agentId: string,
  channelToken: string,
  channelSecret: string,
): Promise<{
  ok: boolean;
  botUserId?: string;
  botName?: string;
  basicId?: string;
  webhookUrl?: string;
  error?: string;
}> {
  const res = await apiFetch(`/api/agents/${agentId}/channels/line`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ channelToken, channelSecret }),
  });
  return res.json();
}

export async function startAgentFeishuRegister(
  agentId: string,
): Promise<{ sessionId?: string; qrUrl?: string; interval?: number; expiresIn?: number; error?: string }> {
  const res = await apiFetch(`/api/agents/${agentId}/channels/feishu/register`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({}),
  });
  return res.json();
}

export async function pollAgentFeishuRegisterStatus(
  agentId: string,
  sessionId: string,
): Promise<{
  status?: "pending" | "confirmed" | "denied" | "expired" | "error";
  connected?: boolean;
  appId?: string;
  botName?: string;
  error?: string;
}> {
  const res = await apiFetch(
    `/api/agents/${agentId}/channels/feishu/register/status?session=${encodeURIComponent(sessionId)}`,
  );
  return res.json();
}

export async function connectAgentFeishu(
  agentId: string,
  appId: string,
  appSecret: string,
  verificationToken: string,
  encryptKey: string,
  useLongConn: boolean,
): Promise<{
  ok: boolean;
  appId?: string;
  botName?: string;
  botOpenId?: string;
  webhookUrl?: string;
  useLongConn?: boolean;
  error?: string;
}> {
  const res = await apiFetch(`/api/agents/${agentId}/channels/feishu`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({
      appId,
      appSecret,
      verificationToken,
      encryptKey,
      useLongConn,
    }),
  });
  return res.json();
}

export async function connectAgentWeCom(
  agentId: string,
  botId: string,
  secret: string,
): Promise<{ ok: boolean; botId?: string; error?: string }> {
  const res = await apiFetch(`/api/agents/${agentId}/channels/wecom`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ botId, secret }),
  });
  return res.json();
}

export async function startAgentWeComRegister(
  agentId: string,
): Promise<{ sessionId?: string; qrUrl?: string; interval?: number; expiresIn?: number; error?: string }> {
  const res = await apiFetch(`/api/agents/${agentId}/channels/wecom/register`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({}),
  });
  return res.json();
}

export async function pollAgentWeComRegisterStatus(
  agentId: string,
  sessionId: string,
): Promise<{
  status?: "pending" | "confirmed" | "expired" | "error";
  connected?: boolean;
  botId?: string;
  error?: string;
}> {
  const res = await apiFetch(
    `/api/agents/${agentId}/channels/wecom/register/status?session=${encodeURIComponent(sessionId)}`,
  );
  return res.json();
}

export async function startAgentWhatsAppLogin(
  agentId: string,
): Promise<{ sessionId?: string; qrCode?: string; status?: string; error?: string }> {
  const res = await apiFetch(`/api/agents/${agentId}/channels/whatsapp/login`, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({}),
  });
  return res.json();
}

export async function pollAgentWhatsAppLoginStatus(
  agentId: string,
  sessionId: string,
): Promise<{
  status?: "wait" | "confirmed" | "expired" | "error";
  connected?: boolean;
  qrCode?: string;
  accountId?: string;
  error?: string;
}> {
  const res = await apiFetch(
    `/api/agents/${agentId}/channels/whatsapp/login/status?session=${encodeURIComponent(sessionId)}`,
  );
  return res.json();
}

export async function disconnectAgentChannel(
  agentId: string,
  type: string,
  accountId: string,
): Promise<{ ok: boolean; error?: string }> {
  const res = await apiFetch(
    `/api/agents/${agentId}/channels/${encodeURIComponent(type)}/${encodeURIComponent(accountId)}`,
    { method: "DELETE" },
  );
  return res.json();
}

export async function createChannelPairCode(
  agentId: string,
  type: string,
  accountId: string,
): Promise<{ code?: string; command?: string; expiresAt?: string; error?: string }> {
  const res = await apiFetch(
    `/api/agents/${agentId}/channels/${encodeURIComponent(type)}/${encodeURIComponent(accountId)}/pair-code`,
    { method: "POST" },
  );
  return res.json();
}

export async function deleteChannelPairing(
  agentId: string,
  type: string,
  accountId: string,
): Promise<{ ok?: boolean; error?: string }> {
  const res = await apiFetch(
    `/api/agents/${agentId}/channels/${encodeURIComponent(type)}/${encodeURIComponent(accountId)}/pairing`,
    { method: "DELETE" },
  );
  return res.json();
}

// Agent configuration archive (Settings → Advanced). The export is a
// ZIP of identity files + the agent's own skills; import replaces both.
export interface AgentArchivePreview {
  ok?: boolean;
  format: "fastclaw-agent" | "workspace";
  name?: string;
  description?: string;
  files: string[];
  skills: string[];
  ignored: string[];
  error?: string;
}

export async function exportAgentArchive(agentId: string): Promise<{ blob: Blob; filename: string }> {
  const res = await apiFetch(`/api/agents/${agentId}/archive`);
  if (!res.ok) {
    const data = await res.json().catch(() => ({}));
    throw new Error(data.error || `Export failed (${res.status})`);
  }
  const disposition = res.headers.get("Content-Disposition") || "";
  const encoded = disposition.match(/filename\*=UTF-8''([^;]+)/i)?.[1];
  const plain = disposition.match(/filename="?([^";]+)"?/i)?.[1];
  const filename = encoded ? decodeURIComponent(encoded) : plain || `${agentId}-config.zip`;
  return { blob: await res.blob(), filename };
}

export async function importAgentArchive(
  agentId: string,
  file: File,
  dryRun: boolean,
): Promise<AgentArchivePreview> {
  const fd = new FormData();
  fd.append("file", file, file.name);
  const res = await apiFetch(`/api/agents/${agentId}/archive${dryRun ? "?dryRun=1" : ""}`, {
    method: "POST",
    body: fd,
  });
  const data = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error(data.error || `Import failed (${res.status})`);
  return data;
}

export async function updateAgentChannel(
  agentId: string,
  type: string,
  accountId: string,
  patch: { sharedIdentity?: boolean },
): Promise<{ ok: boolean; error?: string }> {
  const res = await apiFetch(
    `/api/agents/${agentId}/channels/${encodeURIComponent(type)}/${encodeURIComponent(accountId)}`,
    { method: "PATCH", body: JSON.stringify(patch) },
  );
  return res.json();
}

// ---------- Admin: token usage ----------

export type TokenUsageRange = "24h" | "7d" | "30d";

export interface TokenUsageTotals {
  inputTokens: number;
  outputTokens: number;
  cacheReadTokens: number;
  cacheCreationTokens: number;
  requestCount: number;
}

export interface TokenUsageRank {
  key: string;
  tokens: number;
  inputTokens: number;
  outputTokens: number;
  requestCount: number;
}

export interface TokenUsageReport {
  range: TokenUsageRange;
  totals: TokenUsageTotals;
  topAgents: TokenUsageRank[];
  topUsers: TokenUsageRank[];
}

export async function adminGetTokenUsage(
  range: TokenUsageRange = "7d",
  limit = 10,
): Promise<TokenUsageReport> {
  const res = await apiFetch(`/api/usage?range=${range}&limit=${limit}`);
  return res.json();
}

export interface AgentTokenUsage {
  range: TokenUsageRange;
  agentId: string;
  sessions: TokenUsageRank[];
}

// Per-agent session-level usage, exposed in the agent settings dialog.
// Owner-gated server-side; chat viewers of a public agent get a 403.
export async function getAgentTokenUsage(
  agentId: string,
  range: TokenUsageRange = "7d",
  limit = 50,
): Promise<AgentTokenUsage> {
  const res = await apiFetch(
    `/api/agents/${agentId}/usage?range=${range}&limit=${limit}`,
  );
  return res.json();
}

// Build a same-origin URL to a workspace file. Deliberately carries NO bearer
// token: the web UI is same-origin and the auth middleware reads the session
// cookie, so <img src>, <a href>, and direct downloads authenticate by cookie
// like every other API call. (Putting `?token=<bearer>` in a URL leaked a full
// API credential via Referer, browser history, and reverse-proxy access logs.)
// With sessionId, path is relative to that conversation's folder and the
// server resolves where the folder is.
export function fileUrl(agentId: string, path: string, download = false, sessionId?: string): string {
  const encoded = path.split("/").map(encodeURIComponent).join("/");
  const params = new URLSearchParams();
  if (sessionId) params.set("sessionId", sessionId);
  if (download) params.set("download", "1");
  const qs = params.toString();
  return `/api/agents/${agentId}/files/${encoded}${qs ? "?" + qs : ""}`;
}

// Editable designs (skills/image-to-editable-html): the page runs in a
// sandboxed iframe and posts the user's manual edits up; they are saved to
// <design>/scene/edits.json next to the page, where the skill merges them
// before its next change. htmlPath is the page's workspace path.
export async function saveSceneEdits(agentId: string, htmlPath: string, edits: unknown): Promise<void> {
  const dir = htmlPath.split("/").slice(0, -1).join("/");
  const rel = `${dir ? dir + "/" : ""}scene/edits.json`;
  const encoded = rel.split("/").map(encodeURIComponent).join("/");
  const res = await apiFetch(`/api/agents/${encodeURIComponent(agentId)}/scene-edits/${encoded}`, {
    method: "PUT",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(edits),
  });
  if (!res.ok) throw new Error(`save failed: ${res.status}`);
}

// Workspace version history (per-session git snapshots taken after each
// agent run). Backs the Workspace panel's history dropdown: list commits,
// restore the whole session workspace to one of them.
export interface WorkspaceHistoryEntry {
  hash: string;
  message: string;
  time: number; // unix seconds
}

export async function getSessionHistory(
  agentId: string,
  sessionId: string,
): Promise<WorkspaceHistoryEntry[]> {
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/sessions/${encodeURIComponent(sessionId)}/history`,
  );
  if (!res.ok) return [];
  const data = await res.json();
  return (data.history || []) as WorkspaceHistoryEntry[];
}

export async function restoreSessionHistory(
  agentId: string,
  sessionId: string,
  commit: string,
): Promise<void> {
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/sessions/${encodeURIComponent(sessionId)}/history/restore`,
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ commit }),
    },
  );
  if (!res.ok) throw new Error(`restore failed: ${res.status}`);
}

// Folder-addressed history for the owner's agent-wide file view, where a
// previewed file is known by its chat folder ("sessions/<chat>" or
// "projects/<pid>/<chat>") rather than a session id.
export async function getFolderHistory(
  agentId: string,
  dir: string,
): Promise<WorkspaceHistoryEntry[]> {
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/workspace/history?dir=${encodeURIComponent(dir)}`,
  );
  if (!res.ok) return [];
  const data = await res.json();
  return (data.history || []) as WorkspaceHistoryEntry[];
}

export async function restoreFolderHistory(
  agentId: string,
  dir: string,
  commit: string,
): Promise<void> {
  const res = await apiFetch(
    `/api/agents/${encodeURIComponent(agentId)}/workspace/history/restore`,
    {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ dir, commit }),
    },
  );
  if (!res.ok) throw new Error(`restore failed: ${res.status}`);
}

export function renameTeamTopic(teamId: string, sessionId: string, title: string) {
  return teamRequest<{ ok: boolean }>(`/api/chat/team/topic?${new URLSearchParams({ teamId, sessionId })}`, {
    method: "PATCH", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ title }),
  });
}
export function deleteTeamTopic(teamId: string, sessionId: string) {
  return teamRequest<{ ok: boolean }>(`/api/chat/team/topic?${new URLSearchParams({ teamId, sessionId })}`, { method: "DELETE" });
}

export interface TeamInboxNotice { id: string; agentId: string; sessionId: string; timestamp: number }
export function getTeamInbox() {
  return teamRequest<{ messages: TeamInboxNotice[] }>("/api/chat/team/inbox");
}

// ── Connectors: the caller's own third-party accounts ──────────────────
// Server routes in internal/setup/handlers_connectors.go. Errors come back
// as a closed `code` the UI words itself (connectorErrorText).

export interface ConnectorInfo {
  name: string;
  title: string;
  category?: string;
  description?: string;
  avatarUrl: string;
}

export interface ConnectorCatalog {
  configured: boolean;
  /** Which Connany holds the caller's accounts: their own key, the
   *  deployment's, or none. */
  source?: "" | "user" | "system";
  categories: { name: string; title: string }[];
  connectors: ConnectorInfo[];
}

export interface ConnectorAccount {
  id: string;
  connector: string;
  status: "connected" | "reauth_required";
  name: string;
  accountName?: string;
  workspaceName?: string;
  displayName?: string;
  needsAccess: boolean;
  isDefault: boolean;
}

export interface ConnectorRequestView {
  id: string;
  connector: string;
  kind: "connect" | "reconnect" | "access";
  status: "requested" | "pending" | "connected" | "granted" | "error" | "expired" | "cancelled";
  errorCode?: string;
}

export interface ConnectorAccess {
  canAdd: boolean;
  total: number;
  grants: { id: string | number; type: string; name: string; selection: "all" | "selected"; suspended: boolean; manage_url: string }[];
}

export class ConnectorApiError extends Error {
  constructor(public code: string) {
    super(code);
  }
}

async function connectorJSON<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await apiFetch(path, init);
  const body = await res.json().catch(() => ({}));
  if (!res.ok) throw new ConnectorApiError((body as { code?: string }).code || "service_unavailable");
  return body as T;
}

const jsonInit = (method: string, body?: unknown): RequestInit => ({
  method,
  headers: { "Content-Type": "application/json" },
  ...(body === undefined ? {} : { body: JSON.stringify(body) }),
});

export function getConnectorCatalog(lang: string, fresh = false) {
  return connectorJSON<ConnectorCatalog>(`/api/connectors?${new URLSearchParams({ lang, ...(fresh ? { fresh: "1" } : {}) })}`);
}

export async function getConnectorAccounts(fresh = false) {
  const r = await connectorJSON<{ accounts: ConnectorAccount[] }>(`/api/connector-accounts${fresh ? "?fresh=1" : ""}`);
  return r.accounts;
}

export function updateConnectorAccount(id: string, patch: { name?: string; isDefault?: boolean }) {
  return connectorJSON<{ ok: boolean }>(`/api/connector-accounts/${encodeURIComponent(id)}`, jsonInit("PATCH", patch));
}

export function disconnectConnectorAccount(id: string) {
  return connectorJSON<{ ok: boolean }>(`/api/connector-accounts/${encodeURIComponent(id)}`, jsonInit("DELETE"));
}

export function checkConnectorAccount(id: string) {
  return connectorJSON<{ toolCount: number }>(`/api/connector-accounts/${encodeURIComponent(id)}/check`, jsonInit("POST", {}));
}

export function getConnectorAccess(id: string) {
  return connectorJSON<ConnectorAccess>(`/api/connector-accounts/${encodeURIComponent(id)}/access`);
}

/** Mints the one-use authorization link for exactly one target. */
export function authorizeConnector(target: { requestId: string } | { connector: string } | { reconnectId: string } | { accessId: string }) {
  return connectorJSON<{ url: string; request: ConnectorRequestView }>("/api/connector-authorizations", jsonInit("POST", target));
}

export function getConnectorRequest(id: string) {
  return connectorJSON<ConnectorRequestView>(`/api/connector-requests/${encodeURIComponent(id)}`);
}

export function recheckConnectorRequest(id: string) {
  return connectorJSON<ConnectorRequestView>(`/api/connector-requests/${encodeURIComponent(id)}/recheck`, jsonInit("POST", {}));
}

export function cancelConnectorRequest(id: string) {
  return connectorJSON<ConnectorRequestView>(`/api/connector-requests/${encodeURIComponent(id)}/cancel`, jsonInit("POST", {}));
}

export function confirmConnectorReturn(providerSessionId: string) {
  return connectorJSON<ConnectorRequestView>("/api/connector-requests/confirm", jsonInit("POST", { providerSessionId }));
}

/** System → Tools → Connectors (super admin): where Connany is. The key
 *  never comes back — only whether one is set and its last characters. */
export interface ConnectorsConfig {
  enabled: boolean;
  source: "" | "settings" | "env";
  url: string;
  apiKeySet: boolean;
  apiKeyHint: string;
  envConfigured: boolean;
}

export function getConnectorsConfig() {
  return connectorJSON<ConnectorsConfig>("/api/admin/connectors-config");
}

/** Validates against Connany, saves and applies at once. An empty apiKey
 *  keeps the one already set. */
export function saveConnectorsConfig(url: string, apiKey: string) {
  return connectorJSON<ConnectorsConfig>("/api/admin/connectors-config", jsonInit("PUT", { url, apiKey }));
}

export function clearConnectorsConfig() {
  return connectorJSON<ConnectorsConfig>("/api/admin/connectors-config", jsonInit("DELETE"));
}

/** Console → Tools → Connectors: the caller's own Connany project key,
 *  used for their accounts before the deployment's. The key never comes
 *  back — only whether one is set and its last characters. */
export interface MyConnectorsConfig {
  source: "" | "user" | "system";
  systemAvailable: boolean;
  url: string;
  apiKeySet: boolean;
  apiKeyHint: string;
}

export function getMyConnectorsConfig() {
  return connectorJSON<MyConnectorsConfig>("/api/connectors-config");
}

/** Validates against Connany (public https only), saves and uses it at
 *  once. An empty apiKey keeps the one already set. */
export function saveMyConnectorsConfig(url: string, apiKey: string) {
  return connectorJSON<MyConnectorsConfig>("/api/connectors-config", jsonInit("PUT", { url, apiKey }));
}

/** Back to the deployment's connector service. */
export function clearMyConnectorsConfig() {
  return connectorJSON<MyConnectorsConfig>("/api/connectors-config", jsonInit("DELETE"));
}

// ── Devices: the person's own computers linked through agl ────────────
// (internal/api/machines.go). Agents hand work to the coding agents on
// them (Claude Code, Codex, …) with run_local_agent.

export interface MachineAgent {
  id: string;
  name: string;
  available: boolean;
  // ready | desktop-only | not-found (as agl reports it)
  status: string;
  path: string;
  version: string;
  features: string[];
  installCommand: string;
  guide: string;
  // The owner's choices: whether agents may use it, and the model /
  // reasoning effort its sessions start with ("" = its own default).
  enabled: boolean;
  model: string;
  effort: string;
}

export interface MachineAgentModel {
  id: string;
  name?: string;
  description?: string;
  default?: boolean;
  efforts?: string[];
}

export type MachineAccess = "read_only" | "ask" | "edit" | "full";

export interface Machine {
  id: string;
  name: string;
  hostname: string;
  os: string;
  arch: string;
  version: string;
  online: boolean;
  lastSeenAt: string | null;
  createdAt: string | null;
  agents: MachineAgent[];
  // agl updates: the newest release ("" while unknown), whether this
  // computer is behind it, and whether its agl takes a one-click update
  // (agl ≥ 0.3.5; older ones need `agl update` on the computer).
  latestVersion: string;
  updateAvailable: boolean;
  remoteUpdate: boolean;
  allowAgents: boolean;
  defaultAccess: MachineAccess;
  defaultCwd: string;
}

export interface MachinePairing {
  code: string;
  installCommand: string;
  expiresAt: string;
}

async function machineJSON<T>(path: string, init?: RequestInit): Promise<T> {
  const res = await apiFetch(path, init);
  const body = await res.json().catch(() => ({}));
  if (!res.ok) throw new Error((body as { error?: string }).error || `HTTP ${res.status}`);
  return body as T;
}

const machineInit = (method: string, body?: unknown): RequestInit => ({
  method,
  headers: { "Content-Type": "application/json" },
  body: body === undefined ? undefined : JSON.stringify(body),
});

export async function listMachines(): Promise<Machine[]> {
  return (await machineJSON<{ machines: Machine[] }>("/v1/machines")).machines;
}

export function createMachinePairing(): Promise<MachinePairing> {
  return machineJSON<MachinePairing>("/v1/machines/pairing", machineInit("POST", {}));
}

export function getMachinePairingStatus(code: string) {
  return machineJSON<{ status: "pending" | "connected" | "expired"; machineId?: string }>(
    "/v1/machines/pairing/status",
    machineInit("POST", { code }),
  );
}

export interface MachinePatch {
  name?: string;
  allowAgents?: boolean;
  defaultAccess?: MachineAccess;
  defaultCwd?: string;
  agents?: Record<string, { enabled?: boolean; model?: string; effort?: string }>;
}

export function updateMachine(id: string, patch: MachinePatch) {
  return machineJSON<Machine>(`/v1/machines/${encodeURIComponent(id)}`, machineInit("PATCH", patch));
}

export function deleteMachine(id: string) {
  return machineJSON<{ ok: boolean }>(`/v1/machines/${encodeURIComponent(id)}`, machineInit("DELETE"));
}

// Update the computer's agl to the newest release. Never ends a running
// task: {updated:false, busy} while one runs.
export function updateMachineAgl(id: string) {
  return machineJSON<{ updated: boolean; current: string; latest: string; busy?: number }>(
    `/v1/machines/${encodeURIComponent(id)}/update`,
    machineInit("POST", {}),
  );
}

// Re-detect the computer's local agents now.
export function refreshMachineAgents(id: string) {
  return machineJSON<Machine>(`/v1/machines/${encodeURIComponent(id)}/agents/refresh`, machineInit("POST", {}));
}

export async function getMachineAgentModels(id: string, agent: string): Promise<MachineAgentModel[]> {
  const r = await machineJSON<{ models: MachineAgentModel[] }>(
    `/v1/machines/${encodeURIComponent(id)}/agents/${encodeURIComponent(agent)}/models`,
  );
  return r.models;
}

// Runs the agent read-only with a one-line prompt (uses a little of its quota).
export function testMachineAgent(id: string, agent: string, opts: { model?: string; effort?: string }) {
  return machineJSON<{ durationMs: number; reply: string; model?: string }>(
    `/v1/machines/${encodeURIComponent(id)}/agents/${encodeURIComponent(agent)}/test`,
    machineInit("POST", opts),
  );
}

// A web chat's run_local_agent waiting for the person's approval.
export interface LocalAgentApproval {
  pending: boolean;
  agent?: string;
  machine?: string;
  title?: string;
}

export function getLocalAgentApproval(agentId: string, sessionId: string) {
  const q = new URLSearchParams({ agentId, sessionId });
  return machineJSON<LocalAgentApproval>(`/api/chat/local-agent-approval?${q}`);
}

export function decideLocalAgentApproval(agentId: string, sessionId: string, decision: "allow" | "allow_session" | "deny") {
  return machineJSON<{ ok: boolean }>("/api/chat/local-agent-approval", machineInit("POST", { agentId, sessionId, decision }));
}
