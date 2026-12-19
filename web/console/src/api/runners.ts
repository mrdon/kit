import { apiGet, apiPost } from './client';

// --- Sandbox runners (machines that run agent code in a sandbox) ---

export interface Runner {
  id: string;
  name: string;
  // online, offline, pending (token made, not yet installed) or revoked.
  state: 'online' | 'offline' | 'unknown' | 'pending' | 'expired' | 'revoked';
  hostname: string;
  version: string;
  labels: string[];
  max_sessions: number;
  sessions: number;
  // image in production; host only on a development runner.
  root_mode: string;
  limits: string;
  last_seen_at: string | null;
  token_expires_at: string | null;
  created_at: string;
}

export interface RunnerDownload {
  arch: string;
  url: string;
  sha256: string;
  signed: boolean;
}

export interface RunnersView {
  runners: Runner[];
  // False when this Kit has no Redis, so no runner can connect.
  enabled: boolean;
  version: string;
  downloads: RunnerDownload[];
  sums_url: string;
}

// The token is shown once; Kit keeps only a hash.
export interface RunnerToken {
  token: string;
  name: string;
  expires_at: string;
  install_command: string;
}

export const runnersApi = {
  runners: () => apiGet<RunnersView>('/runners'),
  createRunnerToken: (body: { name?: string; max_sessions?: number }) =>
    apiPost<RunnerToken>('/runners/tokens', body),
  revokeRunner: (id: string) => apiPost<{ ok: boolean }>(`/runners/${encodeURIComponent(id)}/revoke`),
};
