import { useEffect, useState } from 'react';
import { Link, useNavigate } from 'react-router-dom';
import { api, type Agent, type AgentMeta } from '../api';
import { useMe } from '../me';
import { useSetChatContext } from '../chatContext';
import AgentForm, { emptyDraft, toEdit, type AgentDraft } from './agents/AgentForm';
import RunsTable from './agents/Runs';
import { usd } from './agents/format';

// Agents lists the workspace's AI teammates for an admin, and is where one
// is created. Anyone else sees only the runs that were about them: the
// server refuses the rest.
export default function Agents() {
  useSetChatContext('the admin Agents page (AI teammates, their runs and spend)');
  const me = useMe();
  const nav = useNavigate();
  const [agents, setAgents] = useState<Agent[] | null>(null);
  const [meta, setMeta] = useState<AgentMeta | null>(null);
  const [err, setErr] = useState<string | null>(null);
  const [draft, setDraft] = useState<AgentDraft | null>(null);
  const [busy, setBusy] = useState(false);
  const admin = me?.is_admin === true;

  useEffect(() => {
    if (!admin) return;
    api.agents().then(setAgents).catch((e) => setErr(e.message));
    api.agentsMeta().then(setMeta).catch((e) => setErr(e.message));
  }, [admin]);

  if (me && !admin) {
    return (
      <div className="page">
        <Head admin={false} />
        <p className="page-sub">
          Agents are set up by admins. Below are the runs an agent made about you, such as a pass
          over your mailbox. Only you can open what such a run read and wrote.
        </p>
        <RunsTable filter={{}} empty="No agent has run on your behalf." />
      </div>
    );
  }

  const act = async (work: () => Promise<Agent>) => {
    setBusy(true);
    setErr(null);
    try {
      const made = await work();
      nav(`/admin/agents/${made.id}`);
    } catch (e) {
      setErr((e as Error).message);
    } finally {
      setBusy(false);
    }
  };
  const create = () => {
    const body = toEdit(draft!);
    if (typeof body === 'string') return setErr(body);
    void act(() => api.createAgent(body));
  };

  return (
    <div className="page">
      <Head admin />
      <p className="page-sub">
        Named AI teammates with one job each. An agent works the tasks assigned to it with the
        tools you grant, and anything that leaves Kit waits for a person to approve it.
      </p>
      {err && <div className="banner banner-error">{err}</div>}

      {agents && agents.length === 0 && !draft && (
        <p className="empty">No agents yet. Create one, then bind a trigger to it.</p>
      )}
      <div className="card-list">
        {(agents ?? []).map((a) => (
          <Link key={a.id} to={`/admin/agents/${a.id}`} className="card agent-card">
            <div className="card-main">
              <span className="card-title">{a.name}</span>
              <span className="card-desc">{a.charter.split('\n')[0]}</span>
              <span className="card-detail">
                {a.model.replace('anthropic:', '')} · {a.roles.join(', ') || 'no roles'} ·{' '}
                {a.tools.length} tools
              </span>
            </div>
            <div className="card-side">
              <span className="agent-spend-today">
                {usd(a.spent_today_usd)} of {usd(a.daily_budget_usd)} today
              </span>
              <span className={a.enabled ? 'pill pill-ok' : 'pill pill-off'}>
                {a.enabled ? 'Enabled' : 'Disabled'}
              </span>
            </div>
          </Link>
        ))}
      </div>

      {!draft && meta && (
        <div className="drawer-actions">
          <button className="btn" onClick={() => setDraft(emptyDraft())}>
            New agent
          </button>
        </div>
      )}

      {draft && meta && (
        <section className="panel">
          <h2 className="panel-title">New agent</h2>
          <AgentForm meta={meta} draft={draft} onChange={setDraft} editing={false} />
          <div className="drawer-actions">
            <button className="btn" disabled={busy} onClick={create}>
              Create
            </button>
            <button className="btn btn-ghost" onClick={() => setDraft(null)}>
              Cancel
            </button>
          </div>
        </section>
      )}
    </div>
  );
}

function Head({ admin }: { admin: boolean }) {
  return (
    <div className="page-head">
      <nav className="crumbs">
        <Link to="/">Home</Link>
        <span className="crumb-sep">/</span>
        {admin && (
          <>
            <Link to="/admin">Admin</Link>
            <span className="crumb-sep">/</span>
          </>
        )}
        <span>Agents</span>
      </nav>
      <h1>{admin ? 'Agents' : 'Agent runs about you'}</h1>
    </div>
  );
}
