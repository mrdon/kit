import { apiDelete, apiGet, apiPatch, apiPost } from './client';

// The agents pages: named AI teammates, their runs, spend, configuration
// history and reviews. Every route but the two run routes is admin-only on
// the server; a non-admin can read the runs that were about them.

export interface AgentTool {
  name: string;
  // read, write_internal or external: what calling the tool does.
  effect: string;
}

export interface AgentSchedule {
  id: string;
  name: string;
  cron_expr: string;
  timezone: string;
  instructions: string;
  subjects: string;
  paused: boolean;
  next_run_at: string | null;
  last_run_at: string | null;
  last_error: string;
}

export interface AgentBuiltin {
  kind: string;
  summary: string;
  on: boolean;
  detail: string;
  // What the path this agent replaces is doing right now.
  legacy: string;
  needs_role: boolean;
  can_switch: boolean;
}

export interface Agent {
  id: string;
  name: string;
  charter: string;
  model: string;
  icon_emoji: string;
  home_channel: string;
  enabled: boolean;
  max_turns_per_run: number;
  max_runs_per_task: number;
  daily_budget_usd: number;
  roles: string[];
  tools: AgentTool[];
  builtin_kind: string;
  updated_at: string;
  schedules: AgentSchedule[];
  builtin: AgentBuiltin | null;
  version: number;
  spent_today_usd: number;
}

export interface AgentMeta {
  tools: AgentTool[];
  roles: string[];
  models: string[];
  subject_sets: { name: string; description: string }[];
  builtins: { kind: string; name: string; summary: string; needs_role: boolean }[];
}

// AgentEdit is the form. On an edit every field is optional; roles and
// tools, when sent, are the complete lists.
export interface AgentEdit {
  name?: string;
  charter?: string;
  model?: string;
  icon_emoji?: string;
  home_channel?: string;
  enabled?: boolean;
  max_turns_per_run?: number;
  max_runs_per_task?: number;
  daily_budget_usd?: number;
  roles?: string[];
  tools?: string[];
  note?: string;
}

export interface AgentRun {
  id: string;
  agent_id: string;
  agent_name: string;
  task_id: string;
  trigger: string;
  status: string;
  // The person the run was about, by name; '' when it had none.
  subject: string;
  about_me: boolean;
  model: string;
  cost_usd: number;
  tokens_in: number;
  tokens_out: number;
  tokens_cache_read: number;
  tokens_cache_write: number;
  key_source: string;
  key_suffix: string;
  duration_ms: number | null;
  summary: string;
  // The run was about someone else: what it wrote is theirs.
  summary_withheld: boolean;
  error: string;
  version: number;
  created_at: string;
  started_at: string | null;
  finished_at: string | null;
}

export interface AgentRunSignal {
  kind: string;
  label: string;
  detail: string;
  quantity: number;
  at: string;
}

export interface AgentRunDetail extends AgentRun {
  transcript: string;
  transcript_withheld: boolean;
  signals: AgentRunSignal[];
}

export interface AgentSpend {
  daily_budget_usd: number;
  timezone: string;
  today_usd: number;
  days: { day: string; cost_usd: number; runs: number; skipped: number }[];
}

export interface AgentVersion {
  version: number;
  at: string;
  by: string;
  source: string;
  note: string;
  summary: string;
  restored_from: number;
}

export interface ConfigChange {
  field: string;
  label: string;
  before: string;
  after: string;
  lines?: { op: string; text: string }[];
}

export interface AgentVersionDetail extends AgentVersion {
  changes: ConfigChange[];
  config: {
    name: string;
    charter: string;
    model: string;
    roles: string[];
    tools: string[];
  };
}

export interface SignalReport {
  runs: number;
  subject_runs: number;
  live_runs: number;
  cost_usd: number;
  since: string;
  until: string;
  signals: Record<string, number> | null;
  by_version: { version: number; runs: number; cost_usd: number; troubles: number }[] | null;
  notes: { kind: string; detail: string; at: string; run_id: string }[] | null;
}

export interface AgentSignals {
  report: SignalReport;
  labels: Record<string, string>;
  troubles: string[];
  rejection_rate?: number;
  answered?: number;
}

export interface ReviewProposal {
  title: string;
  why: string;
  // Set when the proposal maps onto one setting.
  field: string;
  value: string;
}

export interface AgentReview {
  id: string;
  since: string;
  until: string;
  created_at: string;
  observations: string;
  proposals: ReviewProposal[];
}

export interface ScheduleEdit {
  name?: string;
  cron_expr?: string;
  instructions?: string;
  subjects?: string;
  paused?: boolean;
}

const enc = encodeURIComponent;

export const agentsApi = {
  agents: () => apiGet<Agent[]>('/agents'),
  agentsMeta: () => apiGet<AgentMeta>('/agents/meta'),
  agent: (id: string) => apiGet<Agent>(`/agents/${id}`),
  createAgent: (body: AgentEdit) => apiPost<Agent>('/agents', body),
  addBuiltinAgent: (body: { kind: string; name?: string; roles: string[] }) =>
    apiPost<Agent>('/agents/builtin', body),
  updateAgent: (id: string, body: AgentEdit) => apiPatch<Agent>(`/agents/${id}`, body),
  deleteAgent: (id: string) => apiDelete<{ ok: boolean }>(`/agents/${id}`),
  switchBuiltin: (id: string, on: boolean, role: string) =>
    apiPost<{ message: string; moved: boolean; builtin: AgentBuiltin }>(
      `/agents/${id}/builtin-switch`,
      { on, role },
    ),
  createAgentSchedule: (id: string, body: ScheduleEdit) =>
    apiPost<AgentSchedule>(`/agents/${id}/schedules`, body),
  updateAgentSchedule: (scheduleId: string, body: ScheduleEdit) =>
    apiPatch<AgentSchedule>(`/agent-schedules/${scheduleId}`, body),
  deleteAgentSchedule: (scheduleId: string) =>
    apiDelete<{ ok: boolean }>(`/agent-schedules/${scheduleId}`),
  agentSpend: (id: string, days = 14) => apiGet<AgentSpend>(`/agents/${id}/spend?days=${days}`),
  agentSignals: (id: string, days = 7) =>
    apiGet<AgentSignals>(`/agents/${id}/signals?days=${days}`),
  agentReview: (id: string, reviewId?: string) =>
    apiGet<AgentReview | null>(
      `/agents/${id}/review${reviewId ? `?id=${enc(reviewId)}` : ''}`,
    ),
  agentVersions: (id: string) => apiGet<AgentVersion[]>(`/agents/${id}/versions`),
  agentVersion: (id: string, version: number) =>
    apiGet<AgentVersionDetail>(`/agents/${id}/versions/${version}`),
  restoreAgentVersion: (id: string, version: number, note: string) =>
    apiPost<{ version: number; notes: string[] }>(
      `/agents/${id}/versions/${version}/restore`,
      { note },
    ),
  agentRuns: (filter: { agent?: string; task?: string; limit?: number }) => {
    const q = new URLSearchParams();
    if (filter.agent) q.set('agent', filter.agent);
    if (filter.task) q.set('task', filter.task);
    q.set('limit', String(filter.limit ?? 50));
    return apiGet<AgentRun[]>(`/agent-runs?${q}`);
  },
  agentRun: (id: string) => apiGet<AgentRunDetail>(`/agent-runs/${id}`),
};
