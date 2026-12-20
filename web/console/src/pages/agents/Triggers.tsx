import { useCallback, useEffect, useState } from 'react';
import { api, type Agent, type AgentMeta, type AgentTrigger, type TriggerKind } from '../../api';
import { when } from './format';

interface Props {
  agent: Agent;
  meta: AgentMeta;
}

interface Draft {
  id: string | null;
  kind: string;
  role: string;
  settings: string;
  enabled: boolean;
}

// summary is a binding's settings on one line.
function summary(s: Record<string, unknown>): string {
  const text = Object.entries(s)
    .map(([k, v]) => `${k}: ${typeof v === 'string' ? v : JSON.stringify(v)}`)
    .join(' · ');
  return text.length > 160 ? `${text.slice(0, 160)}...` : text;
}

const pretty = (v: unknown) => JSON.stringify(v ?? {}, null, 2);

// Triggers lists an agent's trigger bindings and edits them: the same
// operations as create_trigger_binding, update_trigger_binding and
// delete_trigger_binding. The kind validates the settings on the server.
export default function Triggers({ agent, meta }: Props) {
  const [list, setList] = useState<AgentTrigger[] | null>(null);
  const [draft, setDraft] = useState<Draft | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const kinds = meta.trigger_kinds;
  const kindOf = (name: string): TriggerKind | undefined => kinds.find((k) => k.name === name);

  const load = useCallback(
    () => api.agentTriggers(agent.id).then(setList).catch((e) => setErr(e.message)),
    [agent.id],
  );
  useEffect(() => {
    void load();
  }, [load]);

  const run = async (work: () => Promise<unknown>) => {
    setBusy(true);
    setErr(null);
    try {
      await work();
      setDraft(null);
      await load();
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  };
  const save = () => {
    const d = draft!;
    let settings: Record<string, unknown>;
    try {
      settings = d.settings.trim() ? JSON.parse(d.settings) : {};
    } catch {
      return setErr('The settings are not valid JSON.');
    }
    void run(() =>
      d.id
        ? api.updateAgentTrigger(d.id, { role: d.role, settings, enabled: d.enabled })
        : api.createAgentTrigger(agent.id, { kind: d.kind, role: d.role, settings, enabled: d.enabled }),
    );
  };
  const add = () => {
    const k = kinds[0];
    setDraft({
      id: null,
      kind: k?.name ?? '',
      role: agent.roles[0] ?? '',
      settings: pretty({}),
      enabled: true,
    });
  };
  const edit = (t: AgentTrigger) =>
    setDraft({ id: t.id, kind: t.kind, role: t.role, settings: pretty(t.settings), enabled: t.enabled });
  const picked = draft ? kindOf(draft.kind) : undefined;

  return (
    <section className="panel">
      {err && <div className="banner banner-error">{err}</div>}
      <p className="field-note">
        A trigger opens tasks for this agent in a role: when mail arrives, a promo falls due, or on
        a schedule. Without one, this agent runs only when it is given a task.
      </p>
      {list && list.length === 0 && !draft && <p className="empty">No triggers.</p>}
      <div className="card-list">
        {(list ?? []).map((t) => (
          <div key={t.id} className="card">
            <div className="card-main">
              <span className="card-title">
                <code>{t.kind}</code> in {t.role}
              </span>
              <span className="card-desc">{summary(t.settings)}</span>
              <span className="card-detail">
                {t.personal && `${t.opted_in} ${t.opted_in === 1 ? 'person' : 'people'} opted in`}
                {t.last_polled_at && `${t.personal ? ' · ' : ''}last checked ${when(t.last_polled_at)}`}
              </span>
              {t.last_error && <span className="error-text">{t.last_error}</span>}
            </div>
            <div className="card-side">
              <span className={t.enabled && t.status === 'ok' ? 'pill pill-ok' : 'pill pill-off'}>
                {!t.enabled ? 'Off' : t.status === 'ok' ? 'On' : t.status}
              </span>
              <button
                className="btn btn-ghost btn-sm"
                disabled={busy}
                onClick={() => void run(() => api.updateAgentTrigger(t.id, { enabled: !t.enabled }))}
              >
                {t.enabled ? 'Switch off' : 'Switch on'}
              </button>
              <button className="btn btn-ghost btn-sm" onClick={() => edit(t)}>
                Edit
              </button>
              <button
                className="btn btn-ghost btn-sm"
                disabled={busy}
                onClick={() => {
                  if (window.confirm('Delete this trigger? Tasks it already opened are kept.')) {
                    void run(() => api.deleteAgentTrigger(t.id));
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
              Kind
              <select
                value={draft.kind}
                disabled={draft.id !== null}
                onChange={(e) => setDraft({ ...draft, kind: e.target.value, settings: pretty({}) })}
              >
                {kinds.map((k) => (
                  <option key={k.name} value={k.name}>
                    {k.name}
                  </option>
                ))}
              </select>
            </label>
            <label className="field">
              Role that owns the tasks
              <select value={draft.role} onChange={(e) => setDraft({ ...draft, role: e.target.value })}>
                {meta.roles.map((r) => (
                  <option key={r} value={r}>
                    {r}
                  </option>
                ))}
              </select>
            </label>
          </div>
          {picked && (
            <p className="field-note">
              {picked.description}
              {picked.personal && ' Each person turns it on for themselves.'}
              {picked.untrusted_input && ' Its input is text anyone can write, so the agent needs read-only tools.'}
            </p>
          )}
          <label className="field">
            Settings (JSON)
            <textarea
              rows={7}
              spellCheck={false}
              value={draft.settings}
              onChange={(e) => setDraft({ ...draft, settings: e.target.value })}
            />
          </label>
          {picked && Object.keys(picked.settings).length > 0 && (
            <details>
              <summary>Settings this kind takes</summary>
              <pre className="field-note">{pretty(picked.settings)}</pre>
            </details>
          )}
          <label className="check">
            <input
              type="checkbox"
              checked={draft.enabled}
              onChange={(e) => setDraft({ ...draft, enabled: e.target.checked })}
            />
            On
          </label>
          <div className="drawer-actions">
            <button className="btn" disabled={busy} onClick={save}>
              {draft.id ? 'Save trigger' : 'Add trigger'}
            </button>
            <button className="btn btn-ghost" onClick={() => setDraft(null)}>
              Cancel
            </button>
          </div>
        </div>
      ) : (
        <div className="drawer-actions">
          <button className="btn" disabled={kinds.length === 0} onClick={add}>
            Add a trigger
          </button>
        </div>
      )}
    </section>
  );
}
