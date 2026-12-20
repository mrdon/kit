import { useState } from 'react';
import { api, type Agent, type AgentMeta, type AgentSchedule } from '../../api';
import { when } from './format';

interface Props {
  agent: Agent;
  meta: AgentMeta;
  onChanged: () => void;
}

interface Draft {
  id: string | null;
  name: string;
  cron_expr: string;
  instructions: string;
  subjects: string;
}

const blank: Draft = { id: null, name: '', cron_expr: '0 9 * * 1', instructions: '', subjects: '' };

// Schedules lists an agent's schedules and edits them: the same
// operations as schedule_agent and update_agent_schedule.
export default function Schedules({ agent, meta, onChanged }: Props) {
  const [draft, setDraft] = useState<Draft | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);

  const run = async (work: () => Promise<unknown>) => {
    setBusy(true);
    setErr(null);
    try {
      await work();
      setDraft(null);
      onChanged();
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  };
  const save = () => {
    const d = draft!;
    const body = { name: d.name, cron_expr: d.cron_expr, instructions: d.instructions };
    void run(() =>
      d.id
        ? api.updateAgentSchedule(d.id, body)
        : api.createAgentSchedule(agent.id, { ...body, subjects: d.subjects }),
    );
  };
  const edit = (s: AgentSchedule) =>
    setDraft({
      id: s.id,
      name: s.name,
      cron_expr: s.cron_expr,
      instructions: s.instructions,
      subjects: s.subjects,
    });

  return (
    <section className="panel">
      {err && <div className="banner banner-error">{err}</div>}
      {agent.schedules.length === 0 && !draft && (
        <p className="empty">No schedules. This agent runs only when it is given a task.</p>
      )}
      <div className="card-list">
        {agent.schedules.map((s) => (
          <div key={s.id} className="card">
            <div className="card-main">
              <span className="card-title">
                {s.name || 'Schedule'} <code>{s.cron_expr}</code>
              </span>
              <span className="card-desc">{s.instructions}</span>
              <span className="card-detail">
                {s.timezone}
                {s.subjects && ` · once per person in ${s.subjects}`}
                {s.next_run_at && ` · next ${when(s.next_run_at)}`}
                {s.last_run_at && ` · last ${when(s.last_run_at)}`}
              </span>
              {s.last_error && <span className="error-text">{s.last_error}</span>}
            </div>
            <div className="card-side">
              <span className={s.paused ? 'pill pill-off' : 'pill pill-ok'}>
                {s.paused ? 'Paused' : 'Active'}
              </span>
              <button
                className="btn btn-ghost btn-sm"
                disabled={busy}
                onClick={() => void run(() => api.updateAgentSchedule(s.id, { paused: !s.paused }))}
              >
                {s.paused ? 'Resume' : 'Pause'}
              </button>
              <button className="btn btn-ghost btn-sm" onClick={() => edit(s)}>
                Edit
              </button>
              <button
                className="btn btn-ghost btn-sm"
                disabled={busy}
                onClick={() => {
                  if (window.confirm('Delete this schedule? Its past runs are kept.')) {
                    void run(() => api.deleteAgentSchedule(s.id));
                  }
                }}
              >
                Delete
              </button>
            </div>
          </div>
        ))}
      </div>

      {draft ? (
        <div className="stack-form agent-schedule-form">
          <div className="field-row">
            <label className="field">
              Label
              <input value={draft.name} onChange={(e) => setDraft({ ...draft, name: e.target.value })} />
            </label>
            <label className="field">
              When (cron, in the workspace's timezone)
              <input
                value={draft.cron_expr}
                onChange={(e) => setDraft({ ...draft, cron_expr: e.target.value })}
              />
              <span className="field-note">minute hour day-of-month month day-of-week</span>
            </label>
          </div>
          <label className="field">
            What to do each time
            <textarea
              rows={4}
              value={draft.instructions}
              onChange={(e) => setDraft({ ...draft, instructions: e.target.value })}
            />
          </label>
          {!draft.id && meta.subject_sets.length > 0 && (
            <label className="field">
              Run once per person in
              <select
                value={draft.subjects}
                onChange={(e) => setDraft({ ...draft, subjects: e.target.value })}
              >
                <option value="">(nobody: one run per fire)</option>
                {meta.subject_sets.map((s) => (
                  <option key={s.name} value={s.name}>
                    {s.name}
                  </option>
                ))}
              </select>
              <span className="field-note">
                {meta.subject_sets.find((s) => s.name === draft.subjects)?.description}
              </span>
            </label>
          )}
          <div className="drawer-actions">
            <button className="btn" disabled={busy} onClick={save}>
              {draft.id ? 'Save schedule' : 'Add schedule'}
            </button>
            <button className="btn btn-ghost" onClick={() => setDraft(null)}>
              Cancel
            </button>
          </div>
        </div>
      ) : (
        <div className="drawer-actions">
          <button className="btn" onClick={() => setDraft(blank)}>
            Add a schedule
          </button>
        </div>
      )}
    </section>
  );
}
