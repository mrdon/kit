// Small formatters shared by the agents pages.

export const usd = (n: number, digits = 2) => `$${n.toFixed(digits)}`;

export const when = (iso: string | null) =>
  iso ? new Date(iso).toLocaleString([], { dateStyle: 'medium', timeStyle: 'short' }) : '';

export function duration(ms: number | null): string {
  if (ms === null) return '';
  if (ms < 1000) return `${ms} ms`;
  const s = Math.round(ms / 1000);
  if (s < 60) return `${s}s`;
  return `${Math.floor(s / 60)}m ${s % 60}s`;
}

const compact = new Intl.NumberFormat([], { notation: 'compact', maximumFractionDigits: 1 });
export const tokens = (n: number) => compact.format(n);

// What each effect class means, in the words the tool picker uses.
export const EFFECTS: Record<string, { label: string; hint: string }> = {
  read: { label: 'Reads', hint: 'Looks things up. Runs without asking.' },
  write_internal: { label: 'Changes Kit', hint: 'Writes inside Kit. Runs without asking.' },
  external: {
    label: 'Leaves Kit',
    hint: 'Sends or posts outside Kit. Every call waits for a person to approve it on a card.',
  },
};

export const STATUS_LABEL: Record<string, string> = {
  queued: 'Queued',
  running: 'Running',
  waiting_decision: 'Waiting for approval',
  completed: 'Finished',
  stopped_limit: 'Stopped at turn limit',
  failed: 'Failed',
  skipped_budget: 'Skipped: budget spent',
  skipped_runs: 'Skipped: too many tries',
};

export function statusClass(status: string): string {
  if (status === 'completed') return 'pill pill-ok';
  if (status === 'failed' || status === 'stopped_limit') return 'pill pill-error';
  return 'pill pill-off';
}

export const KEY_LABEL: Record<string, string> = {
  tenant: 'Your Anthropic key',
  global: "Kit's key",
  mixed: 'Both keys',
};
